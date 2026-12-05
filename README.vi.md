# temporal-common

> Thư viện Go cung cấp **production-ready foundation** cho [Temporal](https://temporal.io) workflow engine.
> Project mới chỉ cần viết business logic — không phải boilerplate.

[![Go Version](https://img.shields.io/badge/go-1.22+-blue.svg)](https://golang.org)
[![License](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

**[🇺🇸 English](README.md)**

---

## Tại sao cần temporal-common?

Mọi project dùng Temporal đều cần viết đi viết lại cùng một boilerplate: retry policy, saga compensation, idempotency key, versioning helper, test utility, và observability. `temporal-common` giải quyết một lần, đúng cách, với default production-safe.

```go
// ❌ Không có temporal-common — mỗi team tự viết lại từ đầu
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

// ✅ Với temporal-common — một dòng
ctx = temporalcommon.WithExternalAPIOptions(ctx)
```

---

## Cài đặt

```bash
go get github.com/yourorg/temporal-common
```

---

## Bắt đầu nhanh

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

    engine.Start(context.Background()) // block đến khi nhận SIGTERM/SIGINT
}
```

---

## Các khái niệm cốt lõi

### 1. Activity Retry Presets

Bốn preset được cấu hình sẵn cho các pattern gọi phổ biến nhất:

| Preset | Dùng cho | Schedule | Số lần retry | Backoff |
|---|---|---|---|---|
| `WithExternalAPIOptions` | API bên thứ ba / đối tác, SaaS, gateway bên ngoài | 5 phút | 5 | 2s×2, tối đa 30s |
| `WithNotificationOptions` | Email, SMS, push — best effort | 2 phút | 3 | 5s cố định |
| `WithInternalServiceOptions` | gRPC/HTTP nội bộ | 1 phút | 10 | 500ms×2, tối đa 10s |
| `WithLongRunningOptions` | Batch job > 5 phút | 24 giờ | 3 | 10s×2, tối đa 5 phút |

```go
func MyWorkflow(ctx workflow.Context, input Input) error {
    // Mỗi preset tự động set ScheduleToClose, StartToClose, HeartbeatTimeout,
    // RetryPolicy, và NonRetryableErrorTypes — tất cả trong một lần gọi.
    extCtx   := temporalcommon.WithExternalAPIOptions(ctx)
    notifCtx := temporalcommon.WithNotificationOptions(ctx)
    grpcCtx  := temporalcommon.WithInternalServiceOptions(ctx)
    batchCtx := temporalcommon.WithLongRunningOptions(ctx)
    // ...
}
```

### 2. Saga Compensation

`Saga` manager xử lý distributed saga rollback tự động theo thứ tự LIFO:

```go
func ProcessRequestWorkflow(ctx workflow.Context, input RequestInput) error {
    saga := temporalcommon.NewSaga(ctx)
    defer saga.Compensate() // tự động rollback LIFO nếu chưa Complete

    // Bước 1: giữ chỗ (reserve) tài nguyên
    var reserve ReserveResult
    if err := workflow.ExecuteActivity(ctx, ReserveActivity, input).Get(ctx, &reserve); err != nil {
        return err
    }
    saga.AddCompensation(ReleaseActivity, reserve.ReservationID) // đăng ký rollback ngay sau khi thành công

    // Bước 2: commit
    if err := workflow.ExecuteActivity(ctx, CommitActivity, input).Get(ctx, nil); err != nil {
        return err // ← Compensate tự động chạy: ReleaseActivity được gọi
    }

    saga.Complete() // thành công — ngăn Compensate rollback
    return nil
}
```

**Pivot point** — đánh dấu điểm không thể rollback hoàn toàn (ví dụ: sau khi một side effect không thể đảo ngược đã được commit ở hệ thống bên ngoài, như dữ liệu đã gửi cho bên thứ ba):

```go
saga.AddCompensation(ReleaseActivity, id) // trước pivot — rollback được
saga.SetPivot()                           // side effect đã commit ra bên ngoài — không thể hoàn tác
// các bước sau pivot vẫn được compensate, nhưng nếu thất bại thì phát ra CompensationError
```

### 3. Error Taxonomy

```go
// Retryable — Temporal sẽ retry theo retry policy
temporalcommon.NewRetryableError("downstream service không khả dụng", err)

// Non-retryable — vi phạm business rule, không bao giờ retry
temporalcommon.NewBusinessError("ValidationFailed", "dữ liệu đầu vào không hợp lệ", err)
// Code do project tự định nghĩa, ví dụ: "NotFound", "AlreadyProcessed", "PermissionDenied", "DuplicateRequest"

// Lỗi compensation — cần con người xử lý
temporalcommon.NewCompensationError("release API từ chối", sagaID, "ReleaseReservation", err)
```

### 4. Idempotency Key

```go
func SubmitActivity(ctx context.Context, input SubmitInput) error {
    info := activity.GetInfo(ctx)

    // Key theo từng lần retry — key khác nhau mỗi lần retry
    // (dùng khi downstream KHÔNG idempotent)
    key := temporalcommon.IdempotencyKey(info)
    // → "workflow-123/submit-act/2"

    // Key ổn định — giống nhau qua các lần retry
    // (dùng khi downstream CÓ idempotent, ví dụ: API nhận header Idempotency-Key)
    key = temporalcommon.IdempotencyKeyNoRetry(info)
    // → "workflow-123/submit-act"
}
```

### 5. Workflow Versioning

Thay đổi workflow đang có running instances một cách an toàn:

```go
func MyWorkflow(ctx workflow.Context, input Input) error {
    // Khai báo TẤT CẢ changes ở đầu workflow — trước mọi branching
    changes := temporalcommon.NewChangeSet(ctx)
    changes.Define("add-validation-step-2024-03", 1)
    changes.Define("new-notify-step-2024-06", 1)

    // Đường mới cho execution mới; instance cũ replay đúng theo path cũ
    if changes.IsEnabled("add-validation-step-2024-03") {
        // chạy bước validation mới
    }
}
```

### 6. Human Approval Gate

Tạm dừng workflow chờ người duyệt:

```go
approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
    ApprovalID:  requestID,
    Description: "Duyệt yêu cầu có tác động lớn",
    Timeout:     48 * time.Hour,
})
if err != nil {
    return err
}
if !approval.Approved {
    return temporalcommon.NewBusinessError("RequestRejected", "yêu cầu không được duyệt", nil)
}
```

Gửi signal từ bên ngoài workflow:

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
    env.AssertCompensationOrder(t, ReleaseActivity) // đảm bảo rollback đúng thứ tự
    env.AssertActivityNotCalled(t, NotifyActivity)
}
```

**Ba loại test bắt buộc cho mỗi feature:**

| Loại | Mục đích | File |
|---|---|---|
| Unit test | Logic thuần, không cần Temporal | `xxx_test.go` |
| Workflow test | TestEnvironment, cover happy/compensation/retry | `xxx_workflow_test.go` |
| Failure scenario | Activity fail, crash recovery, duplicate execution | `xxx_failure_test.go` |

### Testing approval signal

```go
env.RegisterDelayedCallback(func() {
    env.Env().SignalWorkflow(temporalcommon.ApprovalSignalName, temporalcommon.ApprovalResult{
        Approved:   true,
        ApproverID: "approver@example.com",
    })
}, 1*time.Hour)
```

---

## Observability

```go
engine, _ := temporalcommon.New(temporalcommon.Config{
    // Prometheus metrics — expose tại /metrics
    Metrics: temporalcommon.MetricsConfig{Enabled: true},

    // OpenTelemetry tracing — gửi đến OTLP collector
    Tracing: observability.TracingConfig{
        OTLPEndpoint:   "otel-collector:4317",
        ServiceName:    "my-service",
        ServiceVersion: "1.2.0",
        Insecure:       true, // false trong production
    },
})
```

Structured logging qua `go.uber.org/zap` được wire tự động.

### Metrics được collect

| Metric | Loại | Mô tả |
|---|---|---|
| `temporal_workflow_started_total` | Counter | Số workflow được khởi động |
| `temporal_workflow_completed_total` | Counter | Số workflow hoàn thành thành công |
| `temporal_workflow_failed_total` | Counter | Số workflow thất bại |
| `temporal_activity_started_total` | Counter | Số activity task bắt đầu |
| `temporal_activity_completed_total` | Counter | Số activity hoàn thành |
| `temporal_activity_failed_total` | Counter | Số activity thất bại |
| `temporal_activity_execution_latency_seconds` | Histogram | Thời gian thực thi activity |

---

## Cấu trúc repo

```
temporal-common/
├── temporalcommon.go         # Root facade — single import cho consuming project
├── activity/
│   ├── errors.go             # Error taxonomy (Retryable, Business, Compensation)
│   ├── idempotency.go        # IdempotencyKey, IdempotencyKeyNoRetry
│   └── options.go            # Retry preset (ExternalAPI, Notification, InternalService, LongRunning)
├── client/
│   ├── config.go             # Config struct với default an toàn
│   ├── engine.go             # Engine: facade cho Temporal client + worker
│   ├── health.go             # HealthCheck cho readiness probe
│   └── shutdown.go           # Graceful shutdown với drain timeout
├── workflow/
│   ├── saga.go               # Saga manager: LIFO compensation, pivot point
│   ├── versioning.go         # ChangeSet API bọc workflow.GetVersion
│   ├── approval.go           # WaitForApproval: human gate qua signal
│   └── scheduler.go          # CreateSchedule, DeleteSchedule
├── observability/
│   ├── logging.go            # Adapter Zap → Temporal log.Logger
│   ├── metrics.go            # Prometheus MetricsHandler
│   └── tracing.go            # OTLP trace exporter setup
├── testing/
│   ├── environment.go        # TestEnvironment bọc testsuite
│   ├── mock.go               # Fluent MockActivity builder
│   └── assertions.go         # AssertActivityCalled, AssertCompensationOrder
├── examples/
│   ├── loan-disbursement/    # Ví dụ đầy đủ (domain cho vay): saga + versioning + approval
│   └── payment-saga/         # Demo saga compensation tối giản (domain thanh toán)
└── references/
    ├── saga-pattern.md       # Chi tiết Saga manager
    ├── versioning.md         # ChangeSet API, naming convention, cleanup
    ├── retry-presets.md      # Bảng giá trị timeout/retry của từng preset
    ├── testing.md            # Hướng dẫn viết test, test signal approval
    └── observability.md      # Metrics, tracing, search attributes
```

---

## Activity Checklist

Mỗi activity **BẮT BUỘC** phải có:

```go
func XxxActivity(ctx context.Context, input XxxInput) (XxxResult, error) {
    // 1. Lấy idempotency key từ activity info
    info := activity.GetInfo(ctx)
    iKey := temporalcommon.IdempotencyKey(info)

    // 2. Heartbeat nếu operation > 10s
    activity.RecordHeartbeat(ctx, "đang xử lý...")

    // 3. Check idempotency store trước khi thực thi
    // (tránh double-execution khi retry)

    // 4. Classify error đúng loại khi trả về
    // → business error: NewBusinessError
    // → infra error: return err thường (Temporal tự retry)
}
```

## Workflow Checklist

Mỗi workflow **BẮT BUỘC** phải có:

```go
func XxxWorkflow(ctx workflow.Context, input XxxInput) error {
    // 1. Khai báo versioning trước mọi thứ
    changes := temporalcommon.NewChangeSet(ctx)
    changes.Define("...", 1)

    // 2. Khởi tạo saga
    saga := temporalcommon.NewSaga(ctx)
    defer saga.Compensate()

    // 3. Set search attributes
    workflow.UpsertSearchAttributes(ctx, map[string]interface{}{"Stage": "INIT"})

    // 4. Dùng preset options, không tự define ActivityOptions
    ctx = temporalcommon.WithInternalServiceOptions(ctx)

    // 5. AddCompensation ngay sau mỗi step thành công
    saga.AddCompensation(RollbackXxx, result.ID)

    // 6. SetPivot đúng vị trí
    saga.SetPivot()

    // 7. Complete khi thành công
    saga.Complete()
    return nil
}
```

---

## Các lỗi thường gặp

```go
// ❌ Không tự define ActivityOptions trong business workflow
workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
    StartToCloseTimeout: 30 * time.Second, // dùng preset thay thế
})

// ❌ Không dùng time.Now() trong workflow (non-deterministic)
if time.Now().After(deadline) { ... } // dùng workflow.Now(ctx)

// ❌ Compensation activity không được phép fail vĩnh viễn
func ReleaseActivity(ctx context.Context, reservationID string) error {
    return externalAPI.Release(reservationID)
    // Nếu trả về BusinessError → saga bị kẹt mãi mãi
    // ✅ Compensation KHÔNG BAO GIỜ trả về non-retryable error
}

// ❌ Bỏ qua idempotency trong activity
func SubmitActivity(ctx context.Context, input SubmitInput) error {
    return externalAPI.Submit(input)
    // Submit trùng lặp khi retry
    // ✅ Luôn check idempotency key trước khi thực thi
}

// ❌ Gọi Define sau khi đã có branching
if someCondition {
    changes.Define("change-a", 1) // không deterministic khi replay
}
// ✅ Define TẤT CẢ ở đầu workflow, trước mọi if/activity/sleep
```

---

## License

MIT
