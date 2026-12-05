package client

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/workflow"

	"github.com/aupv9/temporal-common/codec"
	"github.com/aupv9/temporal-common/observability"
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

	// Logger receives the Engine's logs and the Temporal SDK's (worker,
	// client, and workflow.GetLogger / activity.GetLogger in your code).
	// Default: a production zap logger writing JSON to stderr. Adapt other
	// loggers with log.NewStructuredLogger(*slog.Logger) from
	// go.temporal.io/sdk/log, or NewZapLogger(*zap.Logger).
	Logger log.Logger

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

	// Worker controls concurrency and rate limits for the Temporal worker.
	Worker WorkerConfig

	// Versioning opts the worker into Worker Deployment Versioning. Zero
	// value: unversioned (every worker of the task queue takes any task).
	Versioning VersioningConfig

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

// WorkerConfig controls Temporal worker concurrency and rate limits. Zero
// values use the defaults listed per field.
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

	// MaxConcurrentWorkflowTaskExecutionSize caps concurrent workflow task
	// executions. Default: the SDK's (1000).
	MaxConcurrentWorkflowTaskExecutionSize int

	// MaxConcurrentLocalActivityExecutionSize caps concurrent local activity
	// executions. Default: the SDK's (1000).
	MaxConcurrentLocalActivityExecutionSize int

	// ActivitiesPerSecond caps how many activities this worker process starts
	// per second, to protect a downstream service from one worker's burst.
	// Applied after tasks are received: set it too low and activities can
	// hit their ScheduleToStart/ScheduleToClose timeouts while waiting.
	// Values below 1 are allowed (0.5 = one every 2s). Default: no limit.
	ActivitiesPerSecond float64

	// TaskQueueActivitiesPerSecond caps activities started per second across
	// all workers of the task queue; the server enforces it, so it holds
	// however many replicas run. The last worker to poll sets the value, so
	// give every replica the same one. Disables eager activity execution.
	// Default: no limit.
	TaskQueueActivitiesPerSecond float64
}

// VersioningConfig enables Worker Deployment Versioning. Workers with the same
// DeploymentName and BuildID form one version of the deployment; the server
// sends new workflows to the deployment's current version, set with
// SetCurrentDeploymentVersion or `temporal worker deployment
// set-current-version` once the new build's workers are running. Until a
// version is made current, its workers receive no new workflows.
type VersioningConfig struct {
	// DeploymentName names the deployment, usually the service
	// (e.g. "payments-worker"). Set together with BuildID.
	DeploymentName string

	// BuildID identifies this build, e.g. the image tag or git commit.
	BuildID string

	// DefaultBehavior applies to workflows registered without their own
	// (see Engine.RegisterWorkflowWithOptions):
	//   - workflow.VersioningBehaviorAutoUpgrade (default): running workflows
	//     move to the current version on their next task, so incompatible
	//     changes still need workflow.GetVersion.
	//   - workflow.VersioningBehaviorPinned: a workflow stays on the version
	//     it started on until it completes, so changes need no GetVersion,
	//     but that version's workers must keep running until its workflows
	//     drain.
	DefaultBehavior workflow.VersioningBehavior
}

// enabled reports whether versioning is configured.
func (v VersioningConfig) enabled() bool {
	return v.DeploymentName != "" || v.BuildID != ""
}

// validate reports configuration errors that applyDefaults cannot fix.
func (c *Config) validate() error {
	if c.TaskQueue == "" {
		return fmt.Errorf("temporal-common: Config.TaskQueue is required")
	}
	v := c.Versioning
	if v.enabled() && (v.DeploymentName == "" || v.BuildID == "") {
		return fmt.Errorf("temporal-common: Config.Versioning needs both DeploymentName and BuildID")
	}
	if !v.enabled() && v.DefaultBehavior != workflow.VersioningBehaviorUnspecified {
		return fmt.Errorf("temporal-common: Config.Versioning.DefaultBehavior needs DeploymentName and BuildID")
	}
	if c.Worker.ActivitiesPerSecond < 0 || c.Worker.TaskQueueActivitiesPerSecond < 0 {
		return fmt.Errorf("temporal-common: activity rate limits must not be negative")
	}
	return nil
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
	if c.Versioning.enabled() && c.Versioning.DefaultBehavior == workflow.VersioningBehaviorUnspecified {
		c.Versioning.DefaultBehavior = workflow.VersioningBehaviorAutoUpgrade
	}
}
