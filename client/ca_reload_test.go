package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

type leafOpts struct {
	dnsNames []string
	ips      []net.IP
	expired  bool
	usage    x509.ExtKeyUsage
}

// issue returns a server certificate signed by the CA.
func (ca testCA) issue(t *testing.T, o leafOpts) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	notAfter := time.Now().Add(time.Hour)
	if o.expired {
		notAfter = time.Now().Add(-time.Minute)
	}
	usage := o.usage
	if usage == 0 {
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "temporal-frontend"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		DNSNames:     o.dnsNames,
		IPAddresses:  o.ips,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsServer serves whichever certificate is current and only handshakes.
type tlsServer struct {
	addr string
	cert atomic.Pointer[tls.Certificate]
}

func startTLSServer(t *testing.T, cert *tls.Certificate) *tlsServer {
	t.Helper()
	s := &tlsServer{}
	s.cert.Store(cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return s.cert.Load(), nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = conn.(*tls.Conn).Handshake()
				_ = conn.Close()
			}()
		}
	}()
	s.addr = ln.Addr().String()
	return s
}

// handshake connects with a copy of the client config, as each new gRPC
// connection does.
func handshake(cfg *tls.Config, addr string) error {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cfg.Clone())
	if err == nil {
		_ = conn.Close()
	}
	return err
}

func writeCAFile(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func caClientConfig(t *testing.T, caFile, serverName, hostPort string) *tls.Config {
	t.Helper()
	cfg, err := buildTLSConfig(&TLSConfig{CAFile: caFile, ServerName: serverName}, hostPort, nil)
	require.NoError(t, err)
	return cfg
}

func TestCAFile_VerifiesLikeStandardTLS(t *testing.T) {
	ca, other := newTestCA(t, "ca-1"), newTestCA(t, "untrusted")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, ca.pem, time.Now())
	cfg := caClientConfig(t, caFile, "temporal.example.com", "")

	cases := []struct {
		name string
		cert *tls.Certificate
		ok   bool
	}{
		{"trusted, matching name", ca.issue(t, leafOpts{dnsNames: []string{"temporal.example.com"}}), true},
		{"untrusted CA", other.issue(t, leafOpts{dnsNames: []string{"temporal.example.com"}}), false},
		{"wrong name", ca.issue(t, leafOpts{dnsNames: []string{"evil.example.com"}}), false},
		{"expired", ca.issue(t, leafOpts{dnsNames: []string{"temporal.example.com"}, expired: true}), false},
		{"client-auth only", ca.issue(t, leafOpts{dnsNames: []string{"temporal.example.com"}, usage: x509.ExtKeyUsageClientAuth}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startTLSServer(t, tc.cert)
			err := handshake(cfg, srv.addr)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestCAFile_VerifiesIPAddressFromHostPort(t *testing.T) {
	ca := newTestCA(t, "ca-1")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, ca.pem, time.Now())
	cfg := caClientConfig(t, caFile, "", "127.0.0.1:7233") // no ServerName: verify the host of HostPort

	withIP := startTLSServer(t, ca.issue(t, leafOpts{ips: []net.IP{net.ParseIP("127.0.0.1")}}))
	assert.NoError(t, handshake(cfg, withIP.addr))

	dnsOnly := startTLSServer(t, ca.issue(t, leafOpts{dnsNames: []string{"localhost"}}))
	assert.Error(t, handshake(cfg, dnsOnly.addr), "the certificate does not cover 127.0.0.1")
}

func TestCAFile_ReloadsRotatedBundle(t *testing.T) {
	oldCA, newCA := newTestCA(t, "ca-old"), newTestCA(t, "ca-new")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, oldCA.pem, time.Now().Add(-time.Minute))
	cfg := caClientConfig(t, caFile, "temporal.example.com", "")
	names := leafOpts{dnsNames: []string{"temporal.example.com"}}
	srv := startTLSServer(t, oldCA.issue(t, names))
	require.NoError(t, handshake(cfg, srv.addr))

	// The server moves to a certificate from the new CA: rejected until the
	// bundle on disk trusts it.
	srv.cert.Store(newCA.issue(t, names))
	require.Error(t, handshake(cfg, srv.addr))

	writeCAFile(t, caFile, newCA.pem, time.Now())
	assert.NoError(t, handshake(cfg, srv.addr), "same config, new bundle — no restart")

	srv.cert.Store(oldCA.issue(t, names))
	assert.Error(t, handshake(cfg, srv.addr), "the old CA is no longer trusted")
}

func TestCAFile_BrokenBundleKeepsTheLastGoodOne(t *testing.T) {
	ca := newTestCA(t, "ca-1")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, ca.pem, time.Now().Add(-time.Minute))
	cfg := caClientConfig(t, caFile, "temporal.example.com", "")
	srv := startTLSServer(t, ca.issue(t, leafOpts{dnsNames: []string{"temporal.example.com"}}))

	writeCAFile(t, caFile, []byte("half-written"), time.Now())
	assert.NoError(t, handshake(cfg, srv.addr))

	require.NoError(t, os.Remove(caFile))
	assert.NoError(t, handshake(cfg, srv.addr))
}

func TestCAFile_NeedsAServerNameToVerify(t *testing.T) {
	ca := newTestCA(t, "ca-1")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, ca.pem, time.Now())

	_, err := buildTLSConfig(&TLSConfig{CAFile: caFile}, "", nil)
	assert.ErrorContains(t, err, "ServerName")
}

func TestCAFile_InvalidAtStartupIsAnError(t *testing.T) {
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeCAFile(t, caFile, []byte("not a certificate"), time.Now())

	_, err := buildTLSConfig(&TLSConfig{CAFile: caFile}, "temporal.example.com:7233", nil)
	assert.Error(t, err)
}
