package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"

	"github.com/aupv9/temporal-common/codec"
	"github.com/aupv9/temporal-common/observability"
)

func baseConfig() Config {
	cfg := Config{TaskQueue: "q"}
	cfg.applyDefaults()
	return cfg
}

type clientOptionsView struct {
	o      client.Options
	extras clientExtras
}

func mustBuild(t *testing.T, cfg Config) (opts clientOptionsView) {
	t.Helper()
	o, extras, err := buildClientOptions(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = extras.tracingShutdown(ctx)
	})
	return clientOptionsView{o: o, extras: extras}
}

func TestBuildClientOptions_Defaults(t *testing.T) {
	v := mustBuild(t, baseConfig())
	assert.Equal(t, "localhost:7233", v.o.HostPort)
	assert.Equal(t, "default", v.o.Namespace)
	assert.Nil(t, v.o.Credentials)
	assert.Nil(t, v.o.ConnectionOptions.TLS, "no TLS unless configured or required by an API key")
	assert.Nil(t, v.o.DataConverter)
	assert.Empty(t, v.o.Interceptors)
	assert.Nil(t, v.extras.metricsRegistry)
}

func TestBuildClientOptions_APIKey_EnablesTLS(t *testing.T) {
	for name, cfg := range map[string]Config{
		"static": func() Config { c := baseConfig(); c.APIKey = "secret"; return c }(),
		"dynamic": func() Config {
			c := baseConfig()
			c.APIKeyFunc = func(context.Context) (string, error) { return "k", nil }
			return c
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			v := mustBuild(t, cfg)
			assert.NotNil(t, v.o.Credentials)
			require.NotNil(t, v.o.ConnectionOptions.TLS, "an API key must never be sent over plaintext")
			assert.Equal(t, uint16(tls.VersionTLS12), v.o.ConnectionOptions.TLS.MinVersion)
			assert.Nil(t, v.o.ConnectionOptions.TLS.RootCAs, "system roots")
		})
	}
}

func TestBuildClientOptions_APIKey_KeepsExplicitTLS(t *testing.T) {
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	certPEM, _ := selfSignedPEM(t, "ca")
	require.NoError(t, os.WriteFile(caFile, certPEM, 0o600))

	cfg := baseConfig()
	cfg.APIKey = "secret"
	cfg.TLS = &TLSConfig{CAFile: caFile, ServerName: "ns.tmprl.cloud"}
	v := mustBuild(t, cfg)

	require.NotNil(t, v.o.ConnectionOptions.TLS)
	assert.Equal(t, "ns.tmprl.cloud", v.o.ConnectionOptions.TLS.ServerName)
	assert.NotNil(t, v.o.ConnectionOptions.TLS.VerifyConnection, "server certificates are verified against the CA file")
}

func TestBuildClientOptions_BothAPIKeyFields_Error(t *testing.T) {
	cfg := baseConfig()
	cfg.APIKey = "super-secret-key"
	cfg.APIKeyFunc = func(context.Context) (string, error) { return "b", nil }
	_, _, err := buildClientOptions(cfg, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "super-secret-key", "the key must not leak into errors")
}

func testKeys(t *testing.T) codec.KeyProvider {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	p, err := codec.NewStaticKeyProvider("k1", map[string][]byte{"k1": k})
	require.NoError(t, err)
	return p
}

func TestBuildClientOptions_Encryption_EncryptsPayloadsAndFailures(t *testing.T) {
	cfg := baseConfig()
	cfg.Encryption = testKeys(t)
	v := mustBuild(t, cfg)

	require.NotNil(t, v.o.DataConverter)
	p, err := v.o.DataConverter.ToPayload("sensitive")
	require.NoError(t, err)
	assert.Equal(t, codec.MetadataEncoding, string(p.Metadata["encoding"]))

	require.NotNil(t, v.o.FailureConverter)
	f := v.o.FailureConverter.ErrorToFailure(errors.New("card 4111-1111 declined"))
	assert.NotContains(t, f.GetMessage(), "4111", "failure messages must not be stored in clear text")
	require.NotNil(t, f.GetEncodedAttributes())
	assert.Equal(t, codec.MetadataEncoding, string(f.GetEncodedAttributes().Metadata["encoding"]))
}

// Causes are failures of their own in the chain sent to the server; each one
// is encrypted, and the worker decrypts the whole chain.
func TestBuildClientOptions_Encryption_EncryptsFailureCauses(t *testing.T) {
	cfg := baseConfig()
	cfg.Encryption = testKeys(t)
	fc := mustBuild(t, cfg).o.FailureConverter
	cause := errors.New("card 4111-1111 declined by issuer")

	f := fc.ErrorToFailure(temporal.NewApplicationErrorWithCause("charge failed", "RetryableError", cause))

	require.NotNil(t, f.GetCause())
	assert.NotContains(t, f.String(), "4111", "no message in the chain is stored in clear text")
	back := fc.FailureToError(f)
	assert.ErrorContains(t, back, "charge failed")
	assert.EqualError(t, errors.Unwrap(back), "card 4111-1111 declined by issuer")
}

func TestBuildClientOptions_EncryptionAndDataConverter_Error(t *testing.T) {
	cfg := baseConfig()
	cfg.Encryption = testKeys(t)
	cfg.DataConverter = codec.NewDataConverter(testKeys(t))
	_, _, err := buildClientOptions(cfg, nil)
	require.Error(t, err)
}

func TestBuildClientOptions_Tracing_AddsTemporalInterceptor(t *testing.T) {
	user := &interceptor.ClientInterceptorBase{}
	cfg := baseConfig()
	cfg.Interceptors = []interceptor.ClientInterceptor{user}
	cfg.Tracing = observability.TracingConfig{OTLPEndpoint: "localhost:4317", Insecure: true, ServiceName: "test"}

	v := mustBuild(t, cfg)
	require.Len(t, v.o.Interceptors, 2, "user interceptor + Temporal tracing interceptor")
	assert.Same(t, user, v.o.Interceptors[0], "user interceptors come first")
	_, isWorkerInterceptor := v.o.Interceptors[1].(interceptor.WorkerInterceptor)
	assert.True(t, isWorkerInterceptor, "the tracing interceptor must also trace workflows and activities")
}

func TestBuildClientOptions_Tracing_OptOut(t *testing.T) {
	cfg := baseConfig()
	cfg.Tracing = observability.TracingConfig{OTLPEndpoint: "localhost:4317", Insecure: true}
	cfg.DisableTemporalTracingInterceptor = true

	v := mustBuild(t, cfg)
	assert.Empty(t, v.o.Interceptors)
}

func TestBuildClientOptions_MissingCertFile_Error(t *testing.T) {
	cfg := baseConfig()
	cfg.TLS = &TLSConfig{CertFile: "/nonexistent/cert.pem", KeyFile: "/nonexistent/key.pem"}
	_, _, err := buildClientOptions(cfg, nil)
	require.Error(t, err)
}

// ---------------------------------------------------------------------------
// mTLS certificate rotation
// ---------------------------------------------------------------------------

func selfSignedPEM(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// writePair writes cert/key and bumps their mtime so the change is visible
// even on filesystems with coarse timestamps.
func writePair(t *testing.T, certFile, keyFile string, certPEM, keyPEM []byte, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
	require.NoError(t, os.Chtimes(certFile, mtime, mtime))
	require.NoError(t, os.Chtimes(keyFile, mtime, mtime))
}

func leafCN(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	require.NotNil(t, c)
	parsed, err := x509.ParseCertificate(c.Certificate[0])
	require.NoError(t, err)
	return parsed.Subject.CommonName
}

func TestCertReloader_PicksUpRotatedCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	c1, k1 := selfSignedPEM(t, "cert-v1")
	writePair(t, certFile, keyFile, c1, k1, time.Now().Add(-time.Minute))

	r, err := newCertReloader(certFile, keyFile, nil)
	require.NoError(t, err)
	got, err := r.GetClientCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "cert-v1", leafCN(t, got))

	c2, k2 := selfSignedPEM(t, "cert-v2")
	writePair(t, certFile, keyFile, c2, k2, time.Now())

	got, err = r.GetClientCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "cert-v2", leafCN(t, got), "the rotated certificate must be served without a restart")
}

func TestCertReloader_BrokenReload_KeepsLastGoodCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	c1, k1 := selfSignedPEM(t, "cert-v1")
	writePair(t, certFile, keyFile, c1, k1, time.Now().Add(-time.Minute))
	r, err := newCertReloader(certFile, keyFile, nil)
	require.NoError(t, err)

	// Half-written rotation: new cert, key not updated yet → mismatch.
	c2, _ := selfSignedPEM(t, "cert-v2")
	require.NoError(t, os.WriteFile(certFile, c2, 0o600))
	require.NoError(t, os.Chtimes(certFile, time.Now(), time.Now()))

	got, err := r.GetClientCertificate(nil)
	require.NoError(t, err, "a failed reload must not break the handshake")
	assert.Equal(t, "cert-v1", leafCN(t, got))

	// Deleted files must not break it either.
	require.NoError(t, os.Remove(certFile))
	got, err = r.GetClientCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "cert-v1", leafCN(t, got))
}

func TestBuildTLSConfig_UsesReloader(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	c1, k1 := selfSignedPEM(t, "cert-v1")
	writePair(t, certFile, keyFile, c1, k1, time.Now())

	tlsCfg, err := buildTLSConfig(&TLSConfig{CertFile: certFile, KeyFile: keyFile}, "temporal.example.com:7233", nil)
	require.NoError(t, err)
	assert.Empty(t, tlsCfg.Certificates, "a static certificate would never rotate")
	require.NotNil(t, tlsCfg.GetClientCertificate)
	got, err := tlsCfg.GetClientCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "cert-v1", leafCN(t, got))
}
