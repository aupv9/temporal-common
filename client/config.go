package client

import (
	"context"
	"time"

	"github.com/yourorg/temporal-common/codec"
	"github.com/yourorg/temporal-common/observability"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
)

// Config is the sole configuration struct a consuming project needs to set.
// Every field has a safe default so projects can start with the minimum:
//
//	Config{HostPort: "localhost:7233", Namespace: "default", TaskQueue: "my-queue"}
type Config struct {
	// HostPort is the Temporal server address. Default: "localhost:7233".
	HostPort string

	// Namespace is the Temporal namespace. Default: "default".
	Namespace string

	// TaskQueue is the task queue this worker listens on. Required.
	TaskQueue string

	// Identity is reported to Temporal for debugging. Defaults to hostname+pid.
	Identity string

	// TLS holds optional mTLS configuration for the Temporal client connection.
	// The client certificate is reloaded from disk when its files change, so
	// certificates can be rotated without restarting the worker.
	TLS *TLSConfig

	// APIKey authenticates with a static API key (e.g. Temporal Cloud).
	// API keys require TLS: when TLS is nil, a TLS connection verified against
	// the system root CAs is used. Mutually exclusive with APIKeyFunc.
	APIKey string

	// APIKeyFunc returns the API key for each request, for keys that are
	// rotated at runtime (e.g. read from a secret manager). Same TLS rule as
	// APIKey. Mutually exclusive with APIKey.
	APIKeyFunc func(ctx context.Context) (string, error)

	// Encryption, when set, encrypts every payload (workflow and activity
	// inputs and results, signals, queries, memos) with AES-256-GCM before it
	// leaves the process, and encodes failure messages and stack traces too.
	// Serve codec.NewCodecHTTPHandler so the Temporal UI/CLI can decrypt.
	// Mutually exclusive with DataConverter.
	Encryption codec.KeyProvider

	// DataConverter replaces the payload converter (advanced). Mutually
	// exclusive with Encryption.
	DataConverter converter.DataConverter

	// Metrics controls Prometheus metrics exposure. Zero value = disabled.
	Metrics MetricsConfig

	// Tracing controls OpenTelemetry trace export. Zero value = disabled.
	// When Tracing.OTLPEndpoint is set, the Temporal OpenTelemetry interceptor
	// is added automatically, so workflows, activities, signals and queries
	// produce spans without extra wiring.
	Tracing observability.TracingConfig

	// DisableTemporalTracingInterceptor stops New from adding the Temporal
	// OpenTelemetry interceptor when tracing is enabled — for projects that
	// pass their own tracing interceptor in Interceptors.
	DisableTemporalTracingInterceptor bool

	// Worker controls concurrency limits for the Temporal worker.
	Worker WorkerConfig

	// ShutdownTimeout is how long the worker waits for in-flight activities to
	// finish after shutdown starts (SIGTERM, ctx cancellation or Shutdown). It is
	// passed to the Temporal worker as WorkerStopTimeout; activities still running
	// when it elapses are cancelled and retried elsewhere per their retry policy.
	// Default: 30s.
	//
	// Long-running activities should watch ctx.Done() or
	// activity.GetWorkerStopChannel(ctx) to checkpoint (heartbeat) and exit early.
	//
	// On Kubernetes, terminationGracePeriodSeconds must exceed ShutdownTimeout plus
	// a few seconds for tracing flush, otherwise the pod is SIGKILLed mid-drain.
	ShutdownTimeout time.Duration

	// Interceptors are additional client interceptors. Interceptors that also
	// implement interceptor.WorkerInterceptor apply to the worker as well.
	Interceptors []interceptor.ClientInterceptor
}

// TLSConfig holds TLS/mTLS settings for the Temporal client.
type TLSConfig struct {
	CertFile   string
	KeyFile    string
	CAFile     string
	ServerName string
}

// MetricsConfig controls Prometheus metrics registration.
type MetricsConfig struct {
	// Enabled turns on Prometheus metric collection.
	Enabled bool
}

// WorkerConfig controls Temporal worker concurrency.
type WorkerConfig struct {
	// MaxConcurrentActivityTaskPollers is the number of goroutines polling for
	// activity tasks. Default: 5.
	MaxConcurrentActivityTaskPollers int

	// MaxConcurrentWorkflowTaskPollers is the number of goroutines polling for
	// workflow tasks. Default: 5.
	MaxConcurrentWorkflowTaskPollers int

	// MaxConcurrentActivityExecutionSize caps concurrent activity executions.
	// Default: 100.
	MaxConcurrentActivityExecutionSize int
}

func (c *Config) applyDefaults() {
	if c.HostPort == "" {
		c.HostPort = "localhost:7233"
	}
	if c.Namespace == "" {
		c.Namespace = "default"
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = 30 * time.Second
	}
	if c.Worker.MaxConcurrentActivityTaskPollers == 0 {
		c.Worker.MaxConcurrentActivityTaskPollers = 5
	}
	if c.Worker.MaxConcurrentWorkflowTaskPollers == 0 {
		c.Worker.MaxConcurrentWorkflowTaskPollers = 5
	}
	if c.Worker.MaxConcurrentActivityExecutionSize == 0 {
		c.Worker.MaxConcurrentActivityExecutionSize = 100
	}
}
