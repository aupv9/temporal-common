# Security

## Authentication

### API keys (Temporal Cloud)

```go
engine, err := temporalcommon.New(temporalcommon.Config{
    HostPort:  "my-ns.a1b2c.tmprl.cloud:7233",
    Namespace: "my-ns.a1b2c",
    TaskQueue: "my-service",
    APIKey:    os.Getenv("TEMPORAL_API_KEY"),
})
```

- API keys require TLS: when `APIKey` / `APIKeyFunc` is set and `Config.TLS` is nil, TLS 1.2+ with the system roots is enabled automatically.
- `APIKeyFunc func(ctx) (string, error)` is called per request — use it to rotate keys without a restart (e.g. read from a secret manager with caching).
- Setting both `APIKey` and `APIKeyFunc` is an error. The key is never logged.

### mTLS

```go
TLS: &temporalcommon.TLSConfig{
    CertFile:   "/etc/temporal/tls/client.pem",
    KeyFile:    "/etc/temporal/tls/client.key",
    CAFile:     "/etc/temporal/tls/ca.pem",
    ServerName: "temporal.internal",
},
```

The client certificate is served through `tls.Config.GetClientCertificate` and reloaded from disk when the cert or key file changes (mtime/size), so cert-manager / Vault rotations take effect without restarting the worker:

- A new certificate is used from the next TLS handshake (gRPC keeps connections open, so this happens on reconnect).
- If a reload fails (half-written file, missing key), the last good certificate stays in use and the error is logged.

The CA file is reloaded the same way, so the **server's CA can be rotated** without restarting: deploy a bundle containing both the old and the new CA, switch the server to its new certificate, then deploy a bundle with only the new CA. `tls.Config` cannot swap root CAs once in use, so with `CAFile` the library performs the standard verification itself on every handshake, against the bundle currently on disk: chain to a trusted CA, server-auth key usage, validity period and the server name — `ServerName`, or the host of `HostPort` (DNS name or IP address). A bundle that fails to load keeps the last good one. Without `CAFile`, Go's standard verification against the system roots applies.

## Payload encryption

Workflow inputs, results, activity arguments, signals, memos — and, with this library, failure messages and stack traces — are stored in Temporal's history. Encrypt them before they leave the worker:

```go
keys, err := temporalcommon.NewStaticKeyProvider("2026-12", map[string][]byte{
    "2026-12": currentKey, // 32 bytes (AES-256)
    "2026-06": previousKey,
})
engine, err := temporalcommon.New(temporalcommon.Config{ /* ... */ Encryption: keys })
```

- AES-256-GCM with a random nonce per payload. The key ID is stored in the payload metadata and authenticated, so a payload cannot be decrypted with a different key.
- **Rotation:** change the current key ID; keep every older key in the provider for as long as any history (including completed workflows within retention) still contains payloads encrypted with it.
- **Migration:** payloads that are not encrypted decode unchanged, so encryption can be enabled on a running system.
- **Do not disable encryption later** — encrypted histories would no longer be readable.
- Implement `KeyProvider` yourself to fetch keys from KMS / Vault.
- Every process that reads or writes payloads must use the same converter: workers via `Config.Encryption`, and services that start workflows or send signals with their own client via `client.Options.DataConverter = temporalcommon.NewEncryptedDataConverter(keys)`.

`Config.DataConverter` accepts a custom converter for advanced cases; it cannot be combined with `Encryption`.

## Codec server

The Temporal Web UI and CLI show encrypted payloads as opaque bytes. Run a codec server so authorised users can read them:

```go
mux.Handle("/codec/", http.StripPrefix("/codec", temporalcommon.NewCodecServer(temporalcommon.CodecServerOptions{
    AllowedOrigins: []string{"https://temporal-ui.example.com"}, // or https://cloud.temporal.io
    Authorize: func(r *http.Request) error {
        return verifyAccessToken(r.Header.Get("Authorization"), r.Header.Get("X-Namespace"))
    },
}, temporalcommon.NewEncryptionCodec(keys))))
```

- It decrypts anything it is sent: **always authorize callers** and serve it over TLS. `Authorize` runs before every encode/decode; an error returns 401 without details. In the Web UI's codec settings, enable "Pass access token" so the UI forwards the user's token in `Authorization` (or "Include cross-origin credentials" for cookie-based auth).
- CORS: the Web UI calls the codec server from the browser. Origins in `AllowedOrigins` (exact scheme/host/port) get the CORS headers, preflights are answered without authorization (browsers send them without credentials), and requests from any other origin are rejected with 403. Requests without an `Origin` header — the CLI, workers — are allowed subject to `Authorize`.
- Configure the endpoint in the Web UI (namespace settings) or `temporal --codec-endpoint`.
- `NewCodecHTTPHandler` is the bare protocol handler without CORS or authorization, for use behind a proxy that already does both.
