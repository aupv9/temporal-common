# temporal-common

> Production-ready Go foundation library for [Temporal](https://temporal.io) workflow engine.
> New projects write only business logic — not boilerplate.

[![CI](https://github.com/aupv9/temporal-common/actions/workflows/ci.yml/badge.svg)](https://github.com/aupv9/temporal-common/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/aupv9/temporal-common.svg)](https://pkg.go.dev/github.com/aupv9/temporal-common)
[![Go Version](https://img.shields.io/badge/go-1.26+-blue.svg)](https://go.dev/dl/)
[![License](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

**[🇻🇳 Tiếng Việt](README.vi.md)**

---

## Why temporal-common?

Every Temporal project needs the same boilerplate: retry policies, saga compensation, idempotency keys, versioning helpers, test utilities, and observability wiring. `temporal-common` solves this once, correctly, with production-safe defaults.

```go
// ❌ Without temporal-common — every team reinvents this
retryPolicy := &temporal.RetryPolicy{
    MaxAttempts:        5,
    InitialInterval:    2 * time.Second,
    BackoffCoefficient: 2.0,
    MaximumInterval:    30 * time.Second,
    NonRetryableErrorTypes: []string{"ValidationFailed", ...},
}
ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
    ScheduleToCloseTimeout: 5 * time.Minute,
    StartToCloseTimeout:    2 * time.Minute,
    HeartbeatTimeout:       30 * time.Second,
    RetryPolicy:            retryPolicy,
})

// ✅ With temporal-common — one line
ctx = temporalcommon.WithExternalAPIOptions(ctx)
```

---

## Installation

```bash
go get github.com/aupv9/temporal-common
```

Requires Go 1.26+ (Temporal Go SDK v1.52). The API may change between minor versions until v1.0.0 — see [CHANGELOG.md](CHANGELOG.md).

---

## Quick Start

```go
package main

import (
    "context"
    tc "github.com/aupv9/temporal-common"
)

func main() {
    engine, err := tc.New(tc.Config{
        HostPort:  "localhost:7233",
        Namespace: "default",
        TaskQueue: "my-service",
    })
    if err != nil {
        panic(err)
    }

    engine.RegisterWorkflow(MyWorkflow)
    engine.RegisterActivity(MyActivity)

    engine.Start(context.Background()) // blocks until SIGTERM/SIGINT
}
```

---

## Core Concepts

### 1. Activity Retry Presets

Four production-calibrated presets cover the most common call patterns:

| Preset | Use Case | Schedule | Attempts | Backoff |
|---|---|---|---|---|
| `WithExternalAPIOptions` | Third-party / partner APIs, SaaS, external gateways | 5 min | 5 | 2s×2, max 30s |
| `WithNotificationOptions` | Email, SMS, push — best effort | 2 min | 3 | 5s fixed |
| `WithInternalServiceOptions` | Internal gRPC/HTTP services | 1 min | 10 | 500ms×2, max 10s |
| `WithLongRunningOptions` | Batch jobs > 5 minutes | 24 hr | 3 | 10s×2, max 5 min |

```go
func MyWorkflow(ctx workflow.Context, input Input) error {
    // Each preset sets ScheduleToClose, StartToClose, HeartbeatTimeout,
    // RetryPolicy, and NonRetryableErrorTypes — all at once.
    extCtx   := temporalcommon.WithExternalAPIOptions(ctx)
    notifCtx := temporalcommon.WithNotificationOptions(ctx)
    grpcCtx  := temporalcommon.WithInternalServiceOptions(ctx)
    batchCtx := temporalcommon.WithLongRunningOptions(ctx)
    // ...
}
```

### 2. Saga Compensation

The `Saga` manager handles distributed saga rollback automatically:

```go
func ProcessRequestWorkflow(ctx workflow.Context, input RequestInput) error {
    saga := temporalcommon.NewSaga(ctx)
    defer saga.Compensate() // auto-rollback LIFO if not completed

    // Step 1: reserve
    var reserve ReserveResult
    if err := workflow.ExecuteActivity(ctx, ReserveActivity, input).Get(ctx, &reserve); err != nil {
        return err
    }
    saga.AddCompensation(ReleaseActivity, reserve.ReservationID) // register rollback immediately

    // Step 2: commit
    if err := workflow.ExecuteActivity(ctx, CommitActivity, input).Get(ctx, nil); err != nil {
        return err // ← Compensate fires: ReleaseActivity runs automatically
    }

    saga.Complete() // success — prevents Compensate from rolling back
    return nil
}
```

**Pivot point** — the saga's irreversible step (e.g. data sent to a third party). Call `SetPivot()` right **after** the pivot step succeeds:

```go
saga.AddCompensation(ReleaseActivity, id)             // before pivot — undone if the pivot fails
if err := commit(ctx); err != nil { return err }      // pivot failed → full rollback
saga.SetPivot()                                       // pivot committed — the saga can only move forward
// A later failure does NOT roll back pre-pivot steps: only compensations added after
// the pivot run, and the DLQ handler gets a PastPivot event for forward recovery.
```

Compensation runs on a disconnected context, so it also runs when the workflow is **cancelled**. Termination and workflow timeouts skip all workflow code — cancel a saga, never terminate it.

Compensation steps retry without limit. A rollback still running after 15 minutes (`WithCompensationStuckAfter`) is reported via `temporal_common_saga_compensation_stuck_total` and an error log; permanent compensation failures and failures after the pivot have their own counters (see [Observability](#observability)).

### 3. Error Taxonomy

```go
// Retryable — Temporal will retry per retry policy
temporalcommon.NewRetryableError("downstream service unavailable", err)

// Non-retryable — business rule violation, never retry
temporalcommon.NewBusinessError("ValidationFailed", "input failed validation", err)
// Codes are defined by your project, e.g. "NotFound", "AlreadyProcessed", "PermissionDenied", "DuplicateRequest"

// Compensation failure — requires human intervention
temporalcommon.NewCompensationError("release API rejected", sagaID, "ReleaseReservation", err)
```

### 4. Idempotency Keys

```go
func SubmitActivity(ctx context.Context, input SubmitInput) (SubmitResult, error) {
    // Stable across retries, unique per workflow run → "workflow-123/<runID>/5"
    key := temporalcommon.IdempotencyKey(activity.GetInfo(ctx))

    var result SubmitResult
    err := temporalcommon.ExecuteIdempotent(ctx, store, key, &result, func() error {
        r, err := externalAPI.Submit(input, key) // pass the key downstream too, if supported
        result = r
        return err
    })
    return result, err
}
```

`ExecuteIdempotent` guarantees the body runs at most once per key:
- a retry after a lost completion gets the recorded result instead of executing again;
- the key is claimed with a lease (renewed while running), so concurrent attempts never both execute — a crashed worker's claim expires after `DefaultLease` (30s);
- if the store is unavailable it fails **closed** with a retryable `IdempotencyStoreUnavailable` error.

Production store: `temporalcommon.NewRedisIdempotencyStore(rdb, "my-service")` with any go-redis v9 client (single node, Sentinel, Cluster). `IdempotencyKeyNoRetry` is a deprecated alias of `IdempotencyKey`.

### 5. Workflow Versioning

Safe in-place changes to running workflows:

```go
func MyWorkflow(ctx workflow.Context, input Input) error {
    // Declare ALL changes at the top — before any branching
    changes := temporalcommon.NewChangeSet(ctx)
    changes.Define("add-validation-step-2024-03", 1)
    changes.Define("new-notify-step-2024-06", 1)

    // New path for new executions; old path replays correctly for existing instances
    if changes.IsEnabled("add-validation-step-2024-03") {
        // run the new validation step
    }

    // ...
}
```

**Worker Deployment Versioning** — set `Config.Versioning` (`DeploymentName`, `BuildID`, default behavior auto-upgrade or pinned) to let the server route each workflow to a build; promote a build with `temporalcommon.SetCurrentDeploymentVersion` from the deploy pipeline. See [references/versioning.md](references/versioning.md).

### 6. Human Approval Gate

```go
approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
    ApprovalID:    requestID,
    Description:   "Approve high-impact request",
    Timeout:       48 * time.Hour,
    Approvers:     []string{"alice", "bob"}, // optional allow-list
    EscalateAfter: 24 * time.Hour,           // optional, calls OnEscalate once
    OnEscalate: func(ctx workflow.Context, req temporalcommon.ApprovalRequest) {
        _ = workflow.ExecuteActivity(temporalcommon.WithNotificationOptions(ctx),
            NotifyManagerActivity, req.ApprovalID).Get(ctx, nil)
    },
})
if err != nil {
    return err
}
if !approval.Approved {
    return temporalcommon.NewBusinessError("RequestRejected", "request was not approved", nil)
}
```

Submit the decision from outside the workflow through the Update API. An invalid decision (no gate waiting for that `ApprovalID`, approver not allowed, already decided) is rejected synchronously and never reaches the history:

```go
result, err := temporalcommon.SubmitApproval(ctx, temporalClient, workflowID, temporalcommon.ApprovalResult{
    ApprovalID: requestID, Approved: true, ApproverID: "alice",
})
```

Signals on `ApprovalSignalName` still work; decisions are matched to gates by `ApprovalID`. `WaitForApproval` handles one gate at a time — for several gates, call `approvals, err := temporalcommon.NewApprovals(ctx)` at the start of the workflow and `approvals.Wait(ctx, req)` per gate; a decision that arrives before its gate opens is kept for it.

### 7. Parallel Fan-out

`ExecuteParallel` keeps at most `DefaultMaxParallelActivities` (50) activities in flight. To change the limit (negative = unlimited) or stop at the first failure:

```go
results, err := temporalcommon.ExecuteParallelWithOptions(ctx, calls,
    temporalcommon.ParallelOptions{MaxConcurrency: 10, FailFast: true})
```

With `FailFast`, in-flight activities are cancelled and the ones never started report `ErrParallelSkipped`. For thousands of items, batch them in child workflows.

### 8. Long-running Workflows (Continue-as-new)

```go
for {
    if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{}) {
        state.Pending = append(state.Pending, temporalcommon.DrainSignals[Item](ctx, "items")...)
        return temporalcommon.ContinueAsNew(ctx, BatchWorkflow, state) // waits for running handlers
    }
    // ... process the next item ...
}
```

It rolls over when the server suggests it or the history reaches `DefaultMaxHistoryLength` (10,000 events). Unread signals are lost at continue-as-new — drain them into the next run's input. Never continue as new with an unfinished saga.

### 9. SLA Monitoring

```go
temporalcommon.WatchSLA(ctx, temporalcommon.SLAPolicy{
    WarnAfter:        time.Hour,
    BreachAfter:      4 * time.Hour,
    OnBreachActivity: PageOnCallActivity, // called once per level with a SLABreach
})
```

Durable timers inside the workflow raise each level exactly once per workflow — however many workers run, and across restarts — and increment `temporal_common_sla_breach_total{level="warn|breach"}`. Pass `Since` to keep counting across continue-as-new. The polling `RegisterWorkflowWithSLA` is deprecated.

### 10. Schedules

```go
err := temporalcommon.UpsertSchedule(ctx, engine.Client(), engine.TaskQueue(), DailyReportWorkflow, input,
    temporalcommon.ScheduleOptions{
        ScheduleID:     "daily-report",
        CronExpression: "0 6 * * *",
        CatchupWindow:  time.Hour,
    })
```

`UpsertSchedule` creates the schedule, or updates it on later deploys; a schedule paused by operators stays paused. Also available: `PauseSchedule`, `UnpauseSchedule`, `TriggerSchedule`. `CreateSchedule` still fails if the schedule exists.

### 11. Security

```go
keys, err := temporalcommon.NewStaticKeyProvider("2026-12", map[string][]byte{
    "2026-12": key, // 32 bytes, AES-256 — load from your secret manager
})
engine, err := temporalcommon.New(temporalcommon.Config{
    HostPort:   "my-ns.a1b2c.tmprl.cloud:7233",
    Namespace:  "my-ns.a1b2c",
    TaskQueue:  "my-service",
    APIKey:     os.Getenv("TEMPORAL_API_KEY"), // TLS is enabled automatically
    Encryption: keys,                          // payloads AND failure messages are encrypted
})
```

- **API keys:** `APIKey`, or `APIKeyFunc` to rotate keys at runtime.
- **mTLS:** the client certificate and the CA bundle in `Config.TLS` are reloaded from disk when the files change, so certificates and the server CA rotate without a restart.
- **Payload encryption:** AES-256-GCM per payload, key ID in metadata. Keep old keys in the provider while any history still uses them.
- **Codec server:** `temporalcommon.NewCodecServer(CodecServerOptions{AllowedOrigins, Authorize}, NewEncryptionCodec(keys))` lets the Web UI (CORS) and the CLI decode payloads for authorized users.

See [references/security.md](references/security.md).

### 12. Worker Limits

```go
Worker: temporalcommon.WorkerConfig{
    MaxConcurrentActivityExecutionSize: 50,
    ActivitiesPerSecond:                20, // this worker process
    TaskQueueActivitiesPerSecond:       100, // all workers of the task queue, enforced by the server
},
```

Protect a downstream service from bursts with `TaskQueueActivitiesPerSecond` (holds however many replicas run) or `ActivitiesPerSecond` (per process). Zero values keep the defaults.

---

## Testing

```go
func TestProcessRequestWorkflow_Compensation(t *testing.T) {
    env := testing.NewTestEnvironment(t)
    defer env.Cleanup()
    env.TrackCompensations()

    env.MockActivity(ReserveActivity).Return(ReserveResult{ReservationID: "rsv-1"}, nil)
    env.MockActivity(CommitActivity).ReturnError(errors.New("downstream service down"))
    env.MockActivity(ReleaseActivity).Return(nil)

    env.ExecuteWorkflow(ProcessRequestWorkflow, RequestInput{ID: "req-1"})

    env.AssertWorkflowFailed(t, "downstream service down")
    env.AssertCompensationOrder(t, ReleaseActivity)
    env.AssertActivityNotCalled(t, NotifyActivity)
}
```

**Three required test types per feature:**

1. **Unit test** — pure logic, no Temporal runtime
2. **Workflow test** — `TestEnvironment`, cover happy / compensation / retry paths
3. **Failure scenario test** — activity failure, crash recovery, duplicate execution

**Replay test** — keep real histories of each workflow type in `testdata/histories` and replay them in CI, so a change that would break running executions fails the build:

```go
func TestReplay(t *testing.T) {
    tctest.ReplayHistoriesFromDir(t, "testdata/histories", ProcessRequestWorkflow)
}
```

Capture fixtures with `tctest.ExportHistory(ctx, client, workflowID, runID, path)`. `examples/loan-disbursement/record_histories_test.go` records them from a local dev server (`go test -tags record_histories ...`).

**Integration tests** — `integration/` runs the library against a real Temporal dev server (downloaded automatically) and Redis: Update validators, schedules, continue-as-new on real history length, encrypted payloads in stored history, graceful shutdown, metrics and the Redis idempotency store.

```bash
make redis-up && make test-integration
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for all development commands and the release process.

---

## Observability

```go
engine, _ := temporalcommon.New(temporalcommon.Config{
    // Prometheus metrics on /metrics endpoint
    Metrics: temporalcommon.MetricsConfig{Enabled: true},

    // OpenTelemetry tracing to OTLP collector
    Tracing: observability.TracingConfig{
        OTLPEndpoint:   "otel-collector:4317",
        ServiceName:    "my-service",
        ServiceVersion: "1.2.0",
        Insecure:       true, // false in production
    },
})
```

When `OTLPEndpoint` is set, the Temporal OpenTelemetry interceptor is added automatically, so workflows and activities produce spans with no extra code. If you pass your own tracing interceptor in `Interceptors`, set `DisableTemporalTracingInterceptor` to avoid duplicate spans.

Logging: pass any Temporal `log.Logger` in `Config.Logger` — `log.NewStructuredLogger(slog.Logger)` from `go.temporal.io/sdk/log`, or `temporalcommon.NewZapLogger(z)`. It receives the engine's, the SDK's and your workflows' logs. Default: a production zap logger.

### Metrics exported

| Metric | Type | Description |
|---|---|---|
| `temporal_workflow_completed` | Counter | Workflows completed successfully |
| `temporal_workflow_failed` | Counter | Workflows that failed |
| `temporal_workflow_canceled` | Counter | Workflows cancelled |
| `temporal_workflow_endtoend_latency` | Histogram | Workflow duration, start to close |
| `temporal_workflow_task_schedule_to_start_latency` | Histogram | Workflow task queueing delay — worker saturation |
| `temporal_workflow_task_execution_failed` | Counter | Workflow task failures (panics, non-determinism) |
| `temporal_activity_execution_latency` | Histogram | Activity execution duration |
| `temporal_activity_execution_failed` | Counter | Activity attempt failures |
| `temporal_activity_schedule_to_start_latency` | Histogram | Activity queueing delay — worker saturation |
| `temporal_worker_task_slots_available` | Gauge | Free task slots per worker |
| `temporal_request` | Counter | Client → server RPCs |
| `temporal_common_metric_registration_errors_total` | Counter | Metrics this library could not register — alert if > 0 |
| `temporal_common_sla_breach_total` | Counter | SLA levels raised by `WatchSLA` (label `level`: `warn`, `breach`) |
| `temporal_common_saga_compensation_stuck_total` | Counter | Sagas still compensating after the stuck threshold (label `step`) |
| `temporal_common_saga_compensation_failed_total` | Counter | Compensation steps that failed permanently (label `step`) |
| `temporal_common_saga_past_pivot_total` | Counter | Sagas that failed after their pivot |

Names are exactly those the Temporal SDK emits, with its tags as labels (`namespace`, `task_queue`, `workflow_type`, `activity_type`, …). Histograms are in seconds. Scrapers using the OpenMetrics format see counters with a `_total` suffix. Worker metrics come from a real worker; the SDK test environment does not emit them.

---

## Repository Structure

```
temporal-common/
├── temporalcommon.go         # Root facade — single import for consuming projects
├── activity/
│   ├── errors.go             # Error taxonomy (Retryable, Business, Compensation)
│   ├── idempotency.go        # IdempotencyKey (stable per run)
│   ├── idempotency_store.go  # ExecuteIdempotent, in-memory and Redis stores
│   └── options.go            # Retry presets (ExternalAPI, Notification, InternalService, LongRunning)
├── client/
│   ├── config.go             # Config struct with safe defaults
│   ├── options.go            # Client options: API key, mTLS rotation, encryption, tracing
│   ├── engine.go             # Engine: Temporal client + worker facade
│   ├── health.go             # HealthCheck for readiness probes
│   ├── start.go              # StartOrAttach: idempotent workflow start
│   └── shutdown.go           # Graceful shutdown with drain timeout
├── codec/
│   └── encryption.go         # AES-256-GCM payload codec, key rotation, codec server
├── workflow/
│   ├── saga.go               # Saga manager: LIFO compensation, pivot point
│   ├── versioning.go         # ChangeSet API over workflow.GetVersion
│   ├── approval.go           # Approval gates: signal + Update, approvers, escalation
│   ├── parallel.go           # ExecuteParallel with concurrency limit and fail-fast
│   ├── continueasnew.go      # ShouldContinueAsNew, ContinueAsNew, DrainSignals
│   ├── sla.go                # WatchSLA: in-workflow SLA timers
│   └── scheduler.go          # UpsertSchedule, Pause/Unpause/Trigger
├── observability/
│   ├── logging.go            # Zap → Temporal log.Logger adapter
│   ├── metrics.go            # Prometheus MetricsHandler
│   └── tracing.go            # OTLP trace exporter setup
├── testing/
│   ├── environment.go        # TestEnvironment wrapping testsuite
│   ├── mock.go               # Fluent MockActivity builder
│   ├── assertions.go         # AssertActivityCalled, AssertCompensationOrder
│   └── replay.go             # ReplayHistoriesFromDir, ExportHistory
├── examples/
│   ├── loan-disbursement/    # Full domain sample (lending): saga + versioning + approval + replay test
│   └── payment-saga/         # Minimal saga compensation demo (payment domain)
├── integration/              # Tests against a real Temporal dev server and Redis (-tags integration)
├── .github/                  # CI, release workflow, Dependabot
├── Makefile                  # test, lint, test-integration, vuln, record-histories
└── references/
    ├── saga-pattern.md
    ├── versioning.md
    ├── retry-presets.md
    ├── testing.md
    ├── observability.md
    └── security.md
```

---

## Design Principles

1. **Users never see Temporal internals** — no `temporal.RetryPolicy` in business code
2. **All defaults are production-safe** — zero values never silently disable timeouts or retries
3. **Compensation-first** — every forward step registers its rollback before moving on
4. **Determinism is enforced** — no `time.Now()`, no raw `rand`, always use `workflow.Now(ctx)`

---

## Common Mistakes

```go
// ❌ Never define ActivityOptions manually in business workflows
workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
    StartToCloseTimeout: 30 * time.Second, // use a preset instead
})

// ❌ Never use time.Now() inside a workflow
if time.Now().After(deadline) { ... } // use workflow.Now(ctx)

// ❌ Never let a compensation activity fail permanently
func ReleaseActivity(ctx context.Context, reservationID string) error {
    return externalAPI.Release(reservationID) // if this returns BusinessError, saga blocks forever
    // ✅ Compensation must never return non-retryable errors
}

// ❌ Never skip idempotency in activities
func SubmitActivity(ctx context.Context, input SubmitInput) error {
    return externalAPI.Submit(input) // duplicate submission on retry
    // ✅ Always check idempotency key first
}
```

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Changes are listed in [CHANGELOG.md](CHANGELOG.md).

---

## License

[MIT](LICENSE)
