# temporal-common — CLAUDE.md

Go library cung cấp **production-ready foundation** cho Temporal workflow engine.
Mục tiêu: project mới chỉ viết business logic, không phải boilerplate.

## Repo Structure

```
temporal-common/
├── client/           # Factory, config, API key / mTLS, health check, graceful shutdown
├── codec/            # Payload encryption (AES-256-GCM), codec server
├── activity/         # Retry presets, error taxonomy, idempotency helpers
├── workflow/         # Saga, versioning, approval, parallel, continue-as-new, SLA, scheduler
├── observability/    # Prometheus metrics, OpenTelemetry tracing, logging
├── testing/          # Test environment, mock builder, assertions, replay tests
├── integration/      # Test với Temporal dev server + Redis thật (-tags integration)
├── examples/
│   ├── loan-disbursement/   # Ví dụ đầy đủ (domain cho vay): saga + versioning + approval
│   └── payment-saga/        # Ví dụ saga tối giản (domain thanh toán)
└── references/              # Chi tiết từng pattern
    ├── saga-pattern.md
    ├── versioning.md
    ├── retry-presets.md
    ├── testing.md
    ├── observability.md
    └── security.md
```

## Core Design Principles

### 1. Người dùng không bao giờ thấy Temporal internals
```go
// ❌ KHÔNG viết thế này
retryPolicy := &temporal.RetryPolicy{MaxAttempts: 5, ...}
ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{RetryPolicy: retryPolicy})

// ✅ Chỉ cần
ctx = temporalcommon.WithExternalAPIOptions(ctx)
```

### 2. Mọi default đều production-safe
- Timeout phải luôn có — không để zero value
- Retry policy phải explicit — không dùng Temporal default ngầm
- Error classification phải tường minh — retryable vs non-retryable

### 3. Compensation-first design
- Saga manager tự động rollback theo LIFO khi có error
- Pivot point phải được đánh dấu tường minh
- Compensation step phải idempotent và retry-able vô hạn

### 4. Determinism is enforced, not optional
- Mọi source of non-determinism phải dùng `workflow.SideEffect`
- Không dùng `time.Now()` — dùng `workflow.Now(ctx)`
- Không dùng `rand` trực tiếp — wrap qua SideEffect

## Error Taxonomy

```go
// Retryable — infrastructure/transient failures
temporalcommon.NewRetryableError("message", cause)

// Non-retryable — business logic violations
temporalcommon.NewBusinessError("ErrorCode", "message", cause)
// ErrorCode do project tự định nghĩa, ví dụ: "ValidationFailed", "NotFound", "AlreadyProcessed", "PermissionDenied", "DuplicateRequest"

// Compensation failure — cần human intervention
temporalcommon.NewCompensationError("message", sagaID, step, cause)
```

## Activity Checklist

Mỗi activity PHẢI có:
1. Extract idempotency key: `temporalcommon.IdempotencyKey(activity.GetInfo(ctx))`
2. Heartbeat nếu operation > 10s: `activity.RecordHeartbeat(ctx, "...")` — cũng là cách activity nhận được cancel; preset bắt workflow bị cancel đợi activity đang chạy xong rồi mới compensate
3. Bọc side effect bằng `temporalcommon.ExecuteIdempotent(ctx, store, key, &result, fn)` — tự trả kết quả đã ghi khi retry và chặn chạy đồng thời
4. Classify errors đúng type khi return

## Workflow Checklist

Mỗi workflow PHẢI có:
1. Khởi tạo saga: `saga := temporalcommon.NewSaga(ctx); defer saga.Compensate()`
2. Set search attributes cho observability
3. Dùng preset options, không tự define ActivityOptions
4. `saga.AddCompensation(...)` ngay sau mỗi step thành công
5. `saga.SetPivot()` ngay SAU khi bước không thể đảo ngược (pivot) thành công — lỗi sau đó KHÔNG rollback các bước trước pivot
6. `saga.Complete()` khi thành công

## Testing Requirements

Mọi feature PHẢI có 3 loại test:
- **Unit test**: logic thuần, không cần Temporal
- **Workflow test**: dùng TestEnvironment, cover happy/compensation/retry path
- **Failure scenario test**: activity fail, orchestrator crash, compensation fail, duplicate execution

Tính năng phụ thuộc hành vi của server thật (Update, schedule, history length, codec, shutdown, Redis) PHẢI có thêm **integration test** trong `integration/` (`make redis-up && make test-integration`).

Workflow đã có running instances PHẢI có **replay test**: `tctest.ReplayHistoriesFromDir(t, "testdata/histories", MyWorkflow)` với history thật (xem `references/testing.md`).

## Versioning Rules

Khi thay đổi workflow đã có running instances — LUÔN dùng `GetVersion`:
```go
v := workflow.GetVersion(ctx, "descriptive-change-id", workflow.DefaultVersion, 1)
if v == 1 { /* new path */ }
// DefaultVersion: old path
```

Xem `references/versioning.md` để biết naming convention và cleanup checklist.

## Common Mistakes — Không làm

```go
// ❌ Tự define ActivityOptions trong business workflow
workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 30 * time.Second})

// ❌ Dùng time.Now() trong workflow (non-deterministic)
if time.Now().After(deadline) { ... }

// ❌ Compensation step có thể fail permanently (saga stuck forever)
func ReleaseActivity(ctx context.Context, reservationID string) error {
    return externalAPI.Release(reservationID) // phải có retry + DLQ fallback
}

// ❌ Bỏ qua idempotency trong activity (double execution khi retry)
func SubmitActivity(ctx context.Context, input SubmitInput) error {
    return externalAPI.Submit(input) // phải check idempotency key trước
}
```

## Quick Reference

```go
import temporalcommon "github.com/aupv9/temporal-common"

// Bootstrap
engine, _ := temporalcommon.New(temporalcommon.Config{...})

// Retry presets
temporalcommon.WithExternalAPIOptions(ctx)     // third-party / partner APIs, SaaS
temporalcommon.WithNotificationOptions(ctx)    // email, SMS, push — best effort
temporalcommon.WithInternalServiceOptions(ctx) // gRPC internal services
temporalcommon.WithLongRunningOptions(ctx)     // jobs > 5 minutes

// Saga
saga := temporalcommon.NewSaga(ctx)
defer saga.Compensate()
saga.AddCompensation(RollbackActivity, payload)
saga.SetPivot()
saga.Complete()

// Versioning
v := workflow.GetVersion(ctx, "change-id", workflow.DefaultVersion, 1)

// Human approval (bên ngoài gửi quyết định bằng temporalcommon.SubmitApproval — Update API)
approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
    ApprovalID: entityID,
    Timeout:    48 * time.Hour,
})
// Nhiều cổng duyệt: approvals, _ := temporalcommon.NewApprovals(ctx); approvals.Wait(ctx, req)

// Song song có giới hạn
results, err := temporalcommon.ExecuteParallelWithOptions(ctx, calls, temporalcommon.ParallelOptions{MaxConcurrency: 10})

// Workflow chạy dài
if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{}) {
    return temporalcommon.ContinueAsNew(ctx, MyWorkflow, state)
}

// SLA (timer trong workflow, không polling)
temporalcommon.WatchSLA(ctx, temporalcommon.SLAPolicy{WarnAfter: time.Hour, BreachAfter: 4 * time.Hour})

// Schedule — gọi mỗi lần deploy
temporalcommon.UpsertSchedule(ctx, engine.Client(), engine.TaskQueue(), MyWorkflow, input, opts)

// Bảo mật: Config{APIKey: ..., Encryption: keyProvider}; codec server: temporalcommon.NewCodecServer(opts, codec) — xem references/security.md
// Vận hành: Config{Logger: ..., Worker: WorkerConfig{TaskQueueActivitiesPerSecond: ...}, Versioning: VersioningConfig{DeploymentName, BuildID}}
// Saga kẹt compensation → metric temporal_common_saga_compensation_stuck_total (WithCompensationStuckAfter)

// Idempotency
key := temporalcommon.IdempotencyKey(activity.GetInfo(ctx)) // ổn định qua retry, duy nhất theo run
err := temporalcommon.ExecuteIdempotent(ctx, store, key, &result, fn)
```

## Trước khi push

`make lint cover` phải sạch (CI chạy cùng version golangci-lint; độ phủ của các package thư viện tối thiểu 85%). Thay đổi người dùng thấy được → ghi vào `## [Unreleased]` trong `CHANGELOG.md`; breaking change ghi dưới **Breaking** — CI chạy `make api-check` (gorelease, so với tag release gần nhất) và fail nếu API exported bị xoá/đổi mà không có mục Breaking. API mới quan trọng → thêm `Example` trong `example*_test.go` ở root. Quy trình release: `CONTRIBUTING.md`.
