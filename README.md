# temporal-common

> Production-ready Go foundation library for [Temporal](https://temporal.io) workflow engine.
> New projects write only business logic — not boilerplate.

[![Go Version](https://img.shields.io/badge/go-1.22+-blue.svg)](https://golang.org)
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
go get github.com/yourorg/temporal-common
```

---

## Quick Start

```go
package main

import (
    "context"
    tc "github.com/yourorg/temporal-common"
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

### 6. Human Approval Gate

```go
approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
    ApprovalID:  requestID,
    Description: "Approve high-impact request",
    Timeout:     48 * time.Hour,
})
if err != nil {
    return err
}
if !approval.Approved {
    return temporalcommon.NewBusinessError("RequestRejected", "request was not approved", nil)
}
```

Send the signal from outside the workflow:

```go
client.SignalWorkflow(ctx, workflowID, runID, temporalcommon.ApprovalSignalName,
    temporalcommon.ApprovalResult{Approved: true, ApproverID: "approver@example.com"})
```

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

Structured logging via `go.uber.org/zap` is wired automatically.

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

Names are exactly those the Temporal SDK emits, with its tags as labels (`namespace`, `task_queue`, `workflow_type`, `activity_type`, …). Histograms are in seconds. Scrapers using the OpenMetrics format see counters with a `_total` suffix. Worker metrics come from a real worker; the SDK test environment does not emit them.

---

## Repository Structure

```
temporal-common/
├── temporalcommon.go         # Root facade — single import for consuming projects
├── activity/
│   ├── errors.go             # Error taxonomy (Retryable, Business, Compensation)
│   ├── idempotency.go        # IdempotencyKey (stable per run)
│   └── options.go            # Retry presets (ExternalAPI, Notification, InternalService, LongRunning)
├── client/
│   ├── config.go             # Config struct with safe defaults
│   ├── engine.go             # Engine: Temporal client + worker facade
│   ├── health.go             # HealthCheck for readiness probes
│   └── shutdown.go           # Graceful shutdown with drain timeout
├── workflow/
│   ├── saga.go               # Saga manager: LIFO compensation, pivot point
│   ├── versioning.go         # ChangeSet API over workflow.GetVersion
│   ├── approval.go           # WaitForApproval: signal-based human gate
│   └── scheduler.go          # CreateSchedule, DeleteSchedule helpers
├── observability/
│   ├── logging.go            # Zap → Temporal log.Logger adapter
│   ├── metrics.go            # Prometheus MetricsHandler
│   └── tracing.go            # OTLP trace exporter setup
├── testing/
│   ├── environment.go        # TestEnvironment wrapping testsuite
│   ├── mock.go               # Fluent MockActivity builder
│   └── assertions.go         # AssertActivityCalled, AssertCompensationOrder
├── examples/
│   ├── loan-disbursement/    # Full domain sample (lending): saga + versioning + approval
│   └── payment-saga/         # Minimal saga compensation demo (payment domain)
└── references/
    ├── saga-pattern.md
    ├── versioning.md
    ├── retry-presets.md
    ├── testing.md
    └── observability.md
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

## License

MIT
