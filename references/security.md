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
- The CA file is loaded once at startup.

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
mux.Handle("/codec/", http.StripPrefix("/codec",
    temporalcommon.NewCodecHTTPHandler(temporalcommon.NewEncryptionCodec(keys))))
```

- It decrypts anything it is sent: **always put it behind authentication** (SSO proxy, mTLS) and restrict who can reach it.
- When the Web UI calls it from the browser, configure CORS for the UI's origin.
- Configure the endpoint in the Web UI (namespace settings) or `temporal --codec-endpoint`.
