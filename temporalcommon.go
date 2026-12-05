// Package temporalcommon provides a production-ready foundation for Temporal
// workflow engine. Consuming projects import this single package and get
// retry presets, saga compensation, versioning, approval patterns, and
// observability — without ever touching Temporal internals.
//
// Quick start:
//
//	engine, err := temporalcommon.New(temporalcommon.Config{
//	    HostPort:  "localhost:7233",
//	    Namespace: "default",
//	    TaskQueue: "my-service",
//	})
//	engine.RegisterWorkflow(MyWorkflow)
//	engine.RegisterActivity(MyActivity)
//	engine.Start(ctx)
package temporalcommon

import (
	"go.temporal.io/sdk/workflow"

	"github.com/aupv9/temporal-common/activity"
	"github.com/aupv9/temporal-common/client"
	"github.com/aupv9/temporal-common/codec"
	"github.com/aupv9/temporal-common/observability"
	wf "github.com/aupv9/temporal-common/workflow"
)

// ---------------------------------------------------------------------------
// Idempotency store
// ---------------------------------------------------------------------------

// IdempotencyStore deduplicates activity executions across retries.
type IdempotencyStore = activity.IdempotencyStore

// NewInMemoryIdempotencyStore creates an in-memory store suitable for tests
// and single-process local development.
var NewInMemoryIdempotencyStore = activity.NewInMemoryIdempotencyStore

// NewRedisIdempotencyStore creates a Redis-backed store for production use from
// any go-redis v9 client (single node, Sentinel or Cluster).
var NewRedisIdempotencyStore = activity.NewRedisIdempotencyStore

// ExecuteIdempotent runs an activity body at most once per key: it returns the
// recorded result if the key already completed, and claims the key so
// concurrent attempts cannot execute it twice. Store outages fail closed with
// a retryable error.
var ExecuteIdempotent = activity.ExecuteIdempotent

// Error types returned by ExecuteIdempotent (Temporal ApplicationError types).
const (
	ErrTypeIdempotencyUnavailable   = activity.ErrTypeIdempotencyUnavailable   // retryable
	ErrTypeIdempotencyInProgress    = activity.ErrTypeIdempotencyInProgress    // retryable
	ErrTypeIdempotencyCorruptResult = activity.ErrTypeIdempotencyCorruptResult // non-retryable
)

// ExecuteIdempotentWithTTL is like ExecuteIdempotent with a custom cache TTL.
var ExecuteIdempotentWithTTL = activity.ExecuteIdempotentWithTTL

// ---------------------------------------------------------------------------
// Client / Engine
// ---------------------------------------------------------------------------

// Config is the sole configuration struct. Every field has a safe default.
type Config = client.Config

// TLSConfig holds mTLS settings for the Temporal client connection.
type TLSConfig = client.TLSConfig

// MetricsConfig controls Prometheus metrics.
type MetricsConfig = client.MetricsConfig

// WorkerConfig controls Temporal worker concurrency and rate limits.
type WorkerConfig = client.WorkerConfig

// VersioningConfig enables Worker Deployment Versioning (Config.Versioning).
type VersioningConfig = client.VersioningConfig

// SetCurrentDeploymentVersion makes a build the current version of a worker
// deployment. Call it from the deploy pipeline once the build's workers run.
var SetCurrentDeploymentVersion = client.SetCurrentDeploymentVersion

// NewZapLogger adapts a *zap.Logger for Config.Logger. For log/slog use
// log.NewStructuredLogger from go.temporal.io/sdk/log.
var NewZapLogger = observability.NewZapLogger

// Engine is the central facade — Temporal client + worker in one struct.
type Engine = client.Engine

// New creates an Engine from the given Config.
var New = client.New

// ---------------------------------------------------------------------------
// Activity presets
// ---------------------------------------------------------------------------

// WithExternalAPIOptions applies production-safe options for calls to external
// systems outside your control (third-party APIs, partner systems, SaaS
// providers): 5 min schedule, 5 attempts, exponential backoff.
func WithExternalAPIOptions(ctx workflow.Context) workflow.Context {
	return activity.WithExternalAPIOptions(ctx)
}

// WithFinancialAPIOptions is the former name of WithExternalAPIOptions.
//
// Deprecated: use WithExternalAPIOptions. The options are identical.
func WithFinancialAPIOptions(ctx workflow.Context) workflow.Context {
	return activity.WithExternalAPIOptions(ctx)
}

// WithNotificationOptions applies options for best-effort notification delivery
// (email, SMS, push): 2 min schedule, 3 attempts, fixed-rate retry.
func WithNotificationOptions(ctx workflow.Context) workflow.Context {
	return activity.WithNotificationOptions(ctx)
}

// WithInternalServiceOptions applies options for internal gRPC service calls:
// 1 min schedule, 10 attempts, fast exponential backoff.
func WithInternalServiceOptions(ctx workflow.Context) workflow.Context {
	return activity.WithInternalServiceOptions(ctx)
}

// WithLongRunningOptions applies options for batch jobs > 5 minutes:
// 24 hr schedule, mandatory heartbeat, 3 attempts.
func WithLongRunningOptions(ctx workflow.Context) workflow.Context {
	return activity.WithLongRunningOptions(ctx)
}

// ---------------------------------------------------------------------------
// Error taxonomy
// ---------------------------------------------------------------------------

// NewRetryableError creates a retryable error for transient infrastructure failures.
// Temporal will retry according to the activity's retry policy.
var NewRetryableError = activity.NewRetryableError

// NewBusinessError creates a non-retryable error for business rule violations.
// code is defined by your project, e.g. "ValidationFailed", "NotFound", "AlreadyProcessed".
var NewBusinessError = activity.NewBusinessError

// NewCompensationError creates a non-retryable error for permanent saga
// compensation failures that require human intervention.
var NewCompensationError = activity.NewCompensationError

// IsBusinessError returns true if err is a business error with the given code.
var IsBusinessError = activity.IsBusinessError

// IsCompensationError returns true if err is a CompensationError.
var IsCompensationError = activity.IsCompensationError

// ---------------------------------------------------------------------------
// Idempotency
// ---------------------------------------------------------------------------

// IdempotencyKey returns "{WorkflowID}/{RunID}/{ActivityID}" — stable across
// retries of the activity, unique per workflow run.
var IdempotencyKey = activity.IdempotencyKey

// IdempotencyKeyNoRetry is the former name of IdempotencyKey.
//
// Deprecated: use IdempotencyKey.
var IdempotencyKeyNoRetry = activity.IdempotencyKeyNoRetry //nolint:staticcheck // deprecated alias re-exported for compatibility

// ---------------------------------------------------------------------------
// Saga
// ---------------------------------------------------------------------------

// Saga manages distributed saga compensation with LIFO rollback and pivot support.
type Saga = wf.Saga

// NewSaga initialises a Saga. Call defer saga.Compensate() immediately after.
// Pass SagaOption values to configure DLQ handling and other behaviour.
func NewSaga(ctx workflow.Context, opts ...wf.SagaOption) *wf.Saga {
	return wf.NewSaga(ctx, opts...)
}

// SagaOption is a functional option for NewSaga.
type SagaOption = wf.SagaOption

// CompensationDLQHandler is notified when a saga compensation step fails permanently.
type CompensationDLQHandler = wf.CompensationDLQHandler

// CompensationFailureEvent carries details of a permanently-failed compensation step.
type CompensationFailureEvent = wf.CompensationFailureEvent

// WithDLQHandler attaches a DLQ handler to a Saga.
// When a compensation step fails permanently the handler is called before
// continuing to the next step.
var WithDLQHandler = wf.WithDLQHandler

// WithCompensationStuckAfter sets how long compensation may run before the
// saga is reported as stuck (SagaCompensationStuckMetric). <= 0 disables it.
var WithCompensationStuckAfter = wf.WithCompensationStuckAfter

// DefaultCompensationStuckAfter is the default stuck-compensation threshold.
const DefaultCompensationStuckAfter = wf.DefaultCompensationStuckAfter

// Saga alert metrics (counters, label "step"); see the workflow package.
const (
	SagaCompensationStuckMetric  = wf.SagaCompensationStuckMetric
	SagaCompensationFailedMetric = wf.SagaCompensationFailedMetric
	SagaPastPivotMetric          = wf.SagaPastPivotMetric
)

// NewActivityDLQHandler creates a DLQ handler that durably routes failure
// events to a Temporal activity (database, PagerDuty, Jira, etc.).
var NewActivityDLQHandler = wf.NewActivityDLQHandler

// NewActivityDLQHandlerWithOptions is like NewActivityDLQHandler with a
// custom activity options function.
var NewActivityDLQHandlerWithOptions = wf.NewActivityDLQHandlerWithOptions

// ---------------------------------------------------------------------------
// Workflow state / query handler
// ---------------------------------------------------------------------------

// QueryCurrentState is the Temporal query type for fetching WorkflowStateSnapshot.
const QueryCurrentState = wf.QueryCurrentState

// WorkflowStateSnapshot is the serialisable snapshot returned by QueryCurrentState.
type WorkflowStateSnapshot = wf.WorkflowStateSnapshot

// WorkflowState provides a standard query interface for any workflow.
// Register at the top of every workflow with NewWorkflowState(ctx).
type WorkflowState = wf.WorkflowState

// NewWorkflowState registers the QueryCurrentState handler and returns a tracker.
func NewWorkflowState(ctx workflow.Context) *wf.WorkflowState {
	return wf.NewWorkflowState(ctx)
}

// ---------------------------------------------------------------------------
// Versioning
// ---------------------------------------------------------------------------

// ChangeSet provides a named, declarative API over workflow.GetVersion.
type ChangeSet = wf.ChangeSet

// NewChangeSet creates a ChangeSet. All Define calls must happen before any
// workflow branching to preserve replay determinism.
func NewChangeSet(ctx workflow.Context) *wf.ChangeSet {
	return wf.NewChangeSet(ctx)
}

// ---------------------------------------------------------------------------
// Human approval
// ---------------------------------------------------------------------------

// ApprovalRequest describes a human approval gate.
type ApprovalRequest = wf.ApprovalRequest

// ApprovalResult is an approval decision (signal/update payload) and the
// outcome of a gate. Always set ApprovalID.
type ApprovalResult = wf.ApprovalResult

// WaitForApproval blocks until a decision for req.ApprovalID arrives (signal
// or Update) or the timeout elapses. One gate at a time — use NewApprovals for
// workflows with several gates.
func WaitForApproval(ctx workflow.Context, req wf.ApprovalRequest) (wf.ApprovalResult, error) {
	return wf.WaitForApproval(ctx, req)
}

// Approvals coordinates several approval gates in one workflow execution.
type Approvals = wf.Approvals

// NewApprovals registers the approval signal and update handlers. Call it once,
// at the start of the workflow.
func NewApprovals(ctx workflow.Context) (*wf.Approvals, error) {
	return wf.NewApprovals(ctx)
}

// SubmitApproval delivers a decision through the workflow Update API; invalid
// decisions are rejected synchronously and never written to history.
var SubmitApproval = wf.SubmitApproval

// ApprovalSignalName is the Temporal signal name for approval decisions.
const ApprovalSignalName = wf.ApprovalSignalName

// ApprovalUpdateName is the Temporal update name for approval decisions.
const ApprovalUpdateName = wf.ApprovalUpdateName

// ---------------------------------------------------------------------------
// Scheduling
// ---------------------------------------------------------------------------

// ScheduleOptions configures a Temporal Schedule for recurring workflows.
type ScheduleOptions = wf.ScheduleOptions

// CreateSchedule registers a recurring workflow schedule with the Temporal server.
// Use engine.Client() to obtain the client argument.
//
// Example:
//
//	err := temporalcommon.CreateSchedule(ctx, engine.Client(), engine.TaskQueue(),
//	    DailyReportWorkflow, DailyReportInput{},
//	    temporalcommon.ScheduleOptions{
//	        ScheduleID:     "daily-report",
//	        CronExpression: "0 6 * * *",
//	    })
var CreateSchedule = wf.CreateSchedule

// DeleteSchedule removes a Temporal Schedule by ID.
var DeleteSchedule = wf.DeleteSchedule

// UpsertSchedule creates the schedule or updates an existing one to match —
// safe to call on every deploy; a paused schedule stays paused.
var UpsertSchedule = wf.UpsertSchedule

// PauseSchedule stops a schedule from starting new runs.
var PauseSchedule = wf.PauseSchedule

// UnpauseSchedule resumes a paused schedule.
var UnpauseSchedule = wf.UnpauseSchedule

// TriggerSchedule starts one run of the schedule immediately.
var TriggerSchedule = wf.TriggerSchedule

// ---------------------------------------------------------------------------
// Idempotent workflow start
// ---------------------------------------------------------------------------

// WorkflowHandle is a lightweight reference to a running or completed workflow execution.
type WorkflowHandle = client.WorkflowHandle

// StartOrAttach starts a workflow, or returns a handle to the existing
// execution with the same workflowID — running (AlreadyRunning) or already
// finished (AlreadyClosed). A finished ID is never re-run, so API retries and
// at-least-once delivery cannot execute the business process twice.
var StartOrAttach = client.StartOrAttach

// StartOrAttachWithOptions is like StartOrAttach with full StartWorkflowOptions.
var StartOrAttachWithOptions = client.StartOrAttachWithOptions

// ---------------------------------------------------------------------------
// SLA monitoring
// ---------------------------------------------------------------------------

// SLAPolicy configures WatchSLA.
type SLAPolicy = wf.SLAPolicy

// SLABreach describes a warn/breach raised by WatchSLA.
type SLABreach = wf.SLABreach

// WatchSLA raises "warn" and "breach" once each, from durable timers inside the
// workflow, when it runs longer than the policy allows. Each level increments
// SLABreachMetric and can call an activity (e.g. to page on-call).
func WatchSLA(ctx workflow.Context, policy wf.SLAPolicy) (stop func()) {
	return wf.WatchSLA(ctx, policy)
}

// SLABreachMetric is the counter WatchSLA increments (label "level").
const SLABreachMetric = wf.SLABreachMetric

// SLA levels reported in SLABreach.Level and the metric's "level" label.
const (
	SLALevelWarn   = wf.SLALevelWarn
	SLALevelBreach = wf.SLALevelBreach
)

// SLAConfig configures the polling SLA monitor.
//
// Deprecated: use WatchSLA inside the workflow.
type SLAConfig = client.SLAConfig

// SLABreachEvent is delivered to SLAConfig.AlertFn on threshold breach.
//
// Deprecated: use WatchSLA inside the workflow.
type SLABreachEvent = client.SLABreachEvent

// ---------------------------------------------------------------------------
// Parallel execution
// ---------------------------------------------------------------------------

// ActivityCall describes a single activity invocation for parallel execution.
type ActivityCall = wf.ActivityCall

// ParallelResult holds the outcome of a single activity in a parallel batch.
type ParallelResult = wf.ParallelResult

// ExecuteParallel runs all activities concurrently (fan-out) and waits for
// all to complete (fan-in). Returns combined errors if any activity fails.
func ExecuteParallel(ctx workflow.Context, calls []wf.ActivityCall) ([]wf.ParallelResult, error) {
	return wf.ExecuteParallel(ctx, calls)
}

// ExecuteParallelBestEffort is like ExecuteParallel but never returns an error.
// Failed activities are recorded in ParallelResult.Err — the caller decides
// which failures are acceptable.
func ExecuteParallelBestEffort(ctx workflow.Context, calls []wf.ActivityCall) []wf.ParallelResult {
	return wf.ExecuteParallelBestEffort(ctx, calls)
}

// ParallelOptions sets the concurrency limit and fail-fast behaviour.
type ParallelOptions = wf.ParallelOptions

// DefaultMaxParallelActivities is ExecuteParallel's default concurrency limit.
const DefaultMaxParallelActivities = wf.DefaultMaxParallelActivities

// ErrParallelSkipped marks activities that FailFast never started.
var ErrParallelSkipped = wf.ErrParallelSkipped

// ExecuteParallelWithOptions is ExecuteParallel with a configurable
// concurrency limit (negative = unlimited) and optional fail-fast.
func ExecuteParallelWithOptions(ctx workflow.Context, calls []wf.ActivityCall, opts wf.ParallelOptions) ([]wf.ParallelResult, error) {
	return wf.ExecuteParallelWithOptions(ctx, calls, opts)
}

// ---------------------------------------------------------------------------
// Continue-as-new
// ---------------------------------------------------------------------------

// ContinueAsNewOptions configures ShouldContinueAsNew.
type ContinueAsNewOptions = wf.ContinueAsNewOptions

// DefaultMaxHistoryLength is ShouldContinueAsNew's default event threshold.
const DefaultMaxHistoryLength = wf.DefaultMaxHistoryLength

// ShouldContinueAsNew reports whether the server suggests continue-as-new or
// the history has reached the configured length.
func ShouldContinueAsNew(ctx workflow.Context, opts wf.ContinueAsNewOptions) bool {
	return wf.ShouldContinueAsNew(ctx, opts)
}

// ContinueAsNew waits for running signal/update handlers, then returns the
// error that continues the workflow as new. Return it from the workflow.
func ContinueAsNew(ctx workflow.Context, workflowFn interface{}, args ...interface{}) error {
	return wf.ContinueAsNew(ctx, workflowFn, args...)
}

// DrainSignals returns every signal already buffered on the named channel, so
// it can be passed to the next run before continuing as new.
func DrainSignals[T any](ctx workflow.Context, signalName string) []T {
	return wf.DrainSignals[T](ctx, signalName)
}

// ---------------------------------------------------------------------------
// Payload encryption
// ---------------------------------------------------------------------------

// KeyProvider supplies encryption keys by ID (current key + older keys for
// decrypting existing histories). Set Config.Encryption to enable encryption.
type KeyProvider = codec.KeyProvider

// NewStaticKeyProvider builds a KeyProvider from fixed 32-byte AES-256 keys.
var NewStaticKeyProvider = codec.NewStaticKeyProvider

// NewEncryptionCodec returns the AES-256-GCM payload codec.
var NewEncryptionCodec = codec.NewEncryptionCodec

// NewEncryptedDataConverter returns a data converter that encrypts payloads —
// for clients built without Engine (e.g. an API service starting workflows).
var NewEncryptedDataConverter = codec.NewDataConverter

// NewCodecServer serves a codec server for the Temporal Web UI / CLI with
// CORS for the UI's origin and an authorization hook.
var NewCodecServer = codec.NewCodecServer

// CodecServerOptions configures NewCodecServer.
type CodecServerOptions = codec.CodecServerOptions

// NewCodecHTTPHandler serves a codec server without CORS or authorization;
// prefer NewCodecServer.
var NewCodecHTTPHandler = codec.NewCodecHTTPHandler

// ---------------------------------------------------------------------------
// Custom activity options builder
// ---------------------------------------------------------------------------

// NewOptionsBuilder creates a fluent builder for workflow.ActivityOptions.
// Use when the four built-in presets don't fit your use case.
var NewOptionsBuilder = activity.NewOptionsBuilder

// ---------------------------------------------------------------------------
// Activity panic recovery
// ---------------------------------------------------------------------------

// WithPanicRecovery wraps an activity function so panics are caught and
// converted to RetryableErrors with the full stack trace.
// Wrap at registration time: engine.RegisterActivity(temporalcommon.WithPanicRecovery(MyActivity))
var WithPanicRecovery = activity.WithPanicRecovery

// ---------------------------------------------------------------------------
// Structured audit trail
// ---------------------------------------------------------------------------

// AuditEventKind classifies audit log entries.
type AuditEventKind = wf.AuditEventKind

const (
	// AuditKindStep records a completed workflow step.
	AuditKindStep = wf.AuditKindStep
	// AuditKindApproval records a human approval decision.
	AuditKindApproval = wf.AuditKindApproval
	// AuditKindCompensation records a saga compensation action.
	AuditKindCompensation = wf.AuditKindCompensation
	// AuditKindStageChange records a workflow stage transition.
	AuditKindStageChange = wf.AuditKindStageChange
	// AuditKindCustom is a catch-all for application-defined events.
	AuditKindCustom = wf.AuditKindCustom
)

// AuditEntry is a single immutable audit record produced inside a workflow.
type AuditEntry = wf.AuditEntry

// AuditWriter is implemented by anything that can persist audit entries.
// In production, use NewActivityAuditWriter. In tests, use NoOpAuditWriter.
type AuditWriter = wf.AuditWriter

// NoOpAuditWriter discards all audit entries. Use in unit tests.
type NoOpAuditWriter = wf.NoOpAuditWriter

// WithAuditTrail attaches an AuditWriter to the workflow context.
// Call once at the top of every workflow.
func WithAuditTrail(ctx workflow.Context, writer wf.AuditWriter) workflow.Context {
	return wf.WithAuditTrail(ctx, writer)
}

// NewActivityAuditWriter creates an AuditWriter that durably persists entries
// by scheduling activityFn (must accept context.Context and AuditEntry, return error).
var NewActivityAuditWriter = wf.NewActivityAuditWriter

// NewActivityAuditWriterWithOptions is like NewActivityAuditWriter with a
// custom activity options function.
var NewActivityAuditWriterWithOptions = wf.NewActivityAuditWriterWithOptions

// AuditStep records a completed workflow step.
func AuditStep(ctx workflow.Context, step, outcome string, details map[string]string) {
	wf.AuditStep(ctx, step, outcome, details)
}

// AuditApproval records a human approval decision.
func AuditApproval(ctx workflow.Context, step string, approved bool) {
	wf.AuditApproval(ctx, step, approved)
}

// AuditCompensation records a saga compensation action.
func AuditCompensation(ctx workflow.Context, step, outcome string, details map[string]string) {
	wf.AuditCompensation(ctx, step, outcome, details)
}

// AuditStageChange records a workflow stage transition.
func AuditStageChange(ctx workflow.Context, from, to string) {
	wf.AuditStageChange(ctx, from, to)
}

// AuditCustom records an arbitrary application event.
func AuditCustom(ctx workflow.Context, step, outcome string, details map[string]string) {
	wf.AuditCustom(ctx, step, outcome, details)
}
