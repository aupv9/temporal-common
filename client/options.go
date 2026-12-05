package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.temporal.io/sdk/client"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"

	"github.com/aupv9/temporal-common/codec"
	"github.com/aupv9/temporal-common/observability"
)

// tracerName is the OpenTelemetry instrumentation name of the Temporal spans.
const tracerName = "github.com/aupv9/temporal-common"

// clientExtras carries what buildClientOptions created besides the options.
type clientExtras struct {
	tracingShutdown func(context.Context) error // never nil
	metricsRegistry *prometheus.Registry        // nil unless metrics are enabled
}

// buildClientOptions maps Config (after applyDefaults) to Temporal client
// options without dialing the server. On error, anything it set up (tracing)
// has already been shut down.
func buildClientOptions(cfg Config, logger log.Logger) (client.Options, clientExtras, error) {
	extras := clientExtras{tracingShutdown: func(context.Context) error { return nil }}
	opts := client.Options{
		HostPort:  cfg.HostPort,
		Namespace: cfg.Namespace,
		Identity:  cfg.Identity,
		Logger:    logger,
	}

	// Authentication and transport security.
	if cfg.APIKey != "" && cfg.APIKeyFunc != nil {
		return client.Options{}, extras, errors.New("temporal-common: set either Config.APIKey or Config.APIKeyFunc, not both")
	}
	if cfg.TLS != nil {
		tlsCfg, err := buildTLSConfig(cfg.TLS, cfg.HostPort, logger)
		if err != nil {
			return client.Options{}, extras, fmt.Errorf("build TLS config: %w", err)
		}
		opts.ConnectionOptions.TLS = tlsCfg
	}
	switch {
	case cfg.APIKey != "":
		opts.Credentials = client.NewAPIKeyStaticCredentials(cfg.APIKey)
	case cfg.APIKeyFunc != nil:
		opts.Credentials = client.NewAPIKeyDynamicCredentials(cfg.APIKeyFunc)
	}
	if opts.Credentials != nil && opts.ConnectionOptions.TLS == nil {
		// API keys must never travel in clear text. RootCAs nil = system roots.
		opts.ConnectionOptions.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	// Payload encryption.
	if cfg.Encryption != nil && cfg.DataConverter != nil {
		return client.Options{}, extras, errors.New("temporal-common: set either Config.Encryption or Config.DataConverter, not both")
	}
	switch {
	case cfg.Encryption != nil:
		dc := codec.NewDataConverter(cfg.Encryption)
		opts.DataConverter = dc
		// Error messages and stack traces can carry sensitive data too.
		opts.FailureConverter = temporal.NewDefaultFailureConverter(temporal.DefaultFailureConverterOptions{
			DataConverter:          dc,
			EncodeCommonAttributes: true,
		})
	case cfg.DataConverter != nil:
		opts.DataConverter = cfg.DataConverter
	}

	// Metrics.
	if cfg.Metrics.Enabled {
		extras.metricsRegistry = prometheus.NewRegistry()
		opts.MetricsHandler = observability.NewPrometheusMetricsHandler(extras.metricsRegistry)
	}

	// Interceptors: user-supplied first, then the Temporal tracing interceptor.
	opts.Interceptors = append(opts.Interceptors, cfg.Interceptors...)
	if cfg.Tracing.OTLPEndpoint != "" {
		tp, shutdown, err := observability.SetupTracing(cfg.Tracing)
		if err != nil {
			return client.Options{}, extras, fmt.Errorf("setup tracing: %w", err)
		}
		extras.tracingShutdown = shutdown
		if !cfg.DisableTemporalTracingInterceptor {
			tracing, err := temporalotel.NewTracingInterceptor(temporalotel.TracerOptions{
				Tracer: tp.Tracer(tracerName),
			})
			if err != nil {
				_ = shutdown(context.Background())
				return client.Options{}, clientExtras{tracingShutdown: func(context.Context) error { return nil }},
					fmt.Errorf("create tracing interceptor: %w", err)
			}
			opts.Interceptors = append(opts.Interceptors, tracing)
		}
	}
	return opts, extras, nil
}

func buildTLSConfig(cfg *TLSConfig, hostPort string, logger log.Logger) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		ServerName: cfg.ServerName,
		MinVersion: tls.VersionTLS12,
	}

	if cfg.CertFile != "" && cfg.KeyFile != "" {
		reloader, err := newCertReloader(cfg.CertFile, cfg.KeyFile, logger)
		if err != nil {
			return nil, err
		}
		tlsCfg.GetClientCertificate = reloader.GetClientCertificate
	}

	if cfg.CAFile != "" {
		roots, err := newCAReloader(cfg.CAFile, logger)
		if err != nil {
			return nil, err
		}
		serverName := cfg.ServerName
		if serverName == "" {
			serverName = hostOf(hostPort)
		}
		if serverName == "" {
			return nil, errors.New("temporal-common: cannot tell which server name to verify; set TLSConfig.ServerName")
		}
		// tls.Config cannot swap RootCAs once in use, so the standard check is
		// replaced by the same check against the CA bundle reloaded from disk:
		// chain to a trusted root, server-auth usage, and the server name
		// (DNS name or IP). Every handshake runs it; nothing is skipped.
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // verified in VerifyConnection, see above
		tlsCfg.VerifyConnection = roots.verifyConnection(serverName)
	}

	return tlsCfg, nil
}

// hostOf returns the host part of host:port (or hostPort itself if it has
// no port).
func hostOf(hostPort string) string {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort
	}
	return host
}

// caReloader holds the CA bundle that server certificates are verified
// against and reloads it when the file changes, so the server's CA can be
// rotated without restarting (deploy a bundle with both CAs, switch the
// server's certificate, then drop the old CA). A reload that fails keeps the
// last good bundle. Like the client certificate, a new bundle applies from
// the next (re)connection on.
type caReloader struct {
	file   string
	logger log.Logger

	mu   sync.Mutex
	pool *x509.CertPool
	seen fileStamp
}

func newCAReloader(file string, logger log.Logger) (*caReloader, error) {
	r := &caReloader{file: file, logger: logger}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// reload loads the bundle; the caller holds mu (or has exclusive access).
func (r *caReloader) reload() error {
	stamp, err := stampOf(r.file)
	if err != nil {
		return fmt.Errorf("read CA file: %w", err)
	}
	data, err := os.ReadFile(r.file)
	if err != nil {
		return fmt.Errorf("read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return fmt.Errorf("parse CA certificate from %s", r.file)
	}
	r.pool, r.seen = pool, stamp
	return nil
}

// current returns the bundle, reloading it first if the file changed.
func (r *caReloader) current() *x509.CertPool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if stamp, err := stampOf(r.file); err == nil && stamp == r.seen {
		return r.pool
	}
	if err := r.reload(); err != nil {
		if r.logger != nil {
			r.logger.Error("CA bundle reload failed — keeping the previous bundle", "caFile", r.file, "error", err)
		}
		return r.pool
	}
	if r.logger != nil {
		r.logger.Info("CA bundle reloaded", "caFile", r.file)
	}
	return r.pool
}

// verifyConnection performs the verification crypto/tls does by default,
// against the current CA bundle.
func (r *caReloader) verifyConnection(serverName string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("tls: server presented no certificate")
		}
		opts := x509.VerifyOptions{
			Roots:         r.current(),
			DNSName:       serverName,
			Intermediates: x509.NewCertPool(),
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		for _, c := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(c)
		}
		if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
			return fmt.Errorf("tls: verify server certificate: %w", err)
		}
		return nil
	}
}

// certReloader serves the client certificate for mTLS handshakes and reloads
// it from disk when the certificate or key file changes, so certificates can
// be rotated without restarting. A reload that fails (e.g. the key file is not
// written yet) keeps the last good certificate and is retried on the next
// handshake. The gRPC connection is long-lived: a rotated certificate is used
// from the next (re)connection on.
type certReloader struct {
	certFile, keyFile string
	logger            log.Logger

	mu       sync.Mutex
	cert     *tls.Certificate
	certSeen fileStamp
	keySeen  fileStamp
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

func stampOf(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{modTime: fi.ModTime(), size: fi.Size()}, nil
}

func newCertReloader(certFile, keyFile string, logger log.Logger) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile, logger: logger}
	if err := r.reload(); err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}
	return r, nil
}

// reload loads the pair from disk; the caller holds mu (or has exclusive access).
func (r *certReloader) reload() error {
	certStamp, err := stampOf(r.certFile)
	if err != nil {
		return err
	}
	keyStamp, err := stampOf(r.keyFile)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert, r.certSeen, r.keySeen = &cert, certStamp, keyStamp
	return nil
}

// GetClientCertificate implements tls.Config.GetClientCertificate.
func (r *certReloader) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	certStamp, certErr := stampOf(r.certFile)
	keyStamp, keyErr := stampOf(r.keyFile)
	changed := certErr != nil || keyErr != nil || certStamp != r.certSeen || keyStamp != r.keySeen
	if !changed {
		return r.cert, nil
	}
	if err := r.reload(); err != nil {
		if r.logger != nil {
			r.logger.Error("mTLS client certificate reload failed — keeping the previous certificate",
				"certFile", r.certFile, "keyFile", r.keyFile, "error", err)
		}
		return r.cert, nil
	}
	if r.logger != nil {
		r.logger.Info("mTLS client certificate reloaded", "certFile", r.certFile)
	}
	return r.cert, nil
}
