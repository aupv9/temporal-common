# temporal-common

> Thư viện Go cung cấp **production-ready foundation** cho [Temporal](https://temporal.io) workflow engine.
> Project mới chỉ cần viết business logic — không phải boilerplate.

[![CI](https://github.com/aupv9/temporal-common/actions/workflows/ci.yml/badge.svg)](https://github.com/aupv9/temporal-common/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/aupv9/temporal-common.svg)](https://pkg.go.dev/github.com/aupv9/temporal-common)
[![Go Version](https://img.shields.io/badge/go-1.26+-blue.svg)](https://go.dev/dl/)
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
go get github.com/aupv9/temporal-common
```

Yêu cầu Go 1.26+ (Temporal Go SDK v1.52). Trước v1.0.0, API có thể thay đổi giữa các bản minor — xem [CHANGELOG.md](CHANGELOG.md).

---

## Bắt đầu nhanh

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

**Pivot point** — bước không thể đảo ngược của saga (ví dụ: dữ liệu đã gửi cho bên thứ ba). Gọi `SetPivot()` ngay **sau** khi bước pivot thành công:

```go
saga.AddCompensation(ReleaseActivity, id)             // trước pivot — được hoàn tác nếu pivot lỗi
if err := commit(ctx); err != nil { return err }      // pivot lỗi → rollback toàn bộ
saga.SetPivot()                                       // pivot đã commit — saga chỉ còn đi tiếp
// Lỗi sau thời điểm này KHÔNG rollback các bước trước pivot: chỉ chạy compensation
// đăng ký sau pivot, và DLQ handler nhận sự kiện PastPivot để xử lý tiến (forward recovery).
```

Compensation chạy trên disconnected context nên vẫn chạy khi workflow bị **cancel**. Terminate và workflow timeout bỏ qua toàn bộ code của workflow — hãy cancel saga, đừng terminate.

Các bước compensation retry không giới hạn. Rollback còn chạy sau 15 phút (`WithCompensationStuckAfter`) sẽ được báo qua `temporal_common_saga_compensation_stuck_total` kèm log lỗi; compensation thất bại hẳn và lỗi sau pivot có counter riêng (xem [Observability](#observability)).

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
func SubmitActivity(ctx context.Context, input SubmitInput) (SubmitResult, error) {
    // Ổn định qua các lần retry, duy nhất theo từng workflow run → "workflow-123/<runID>/5"
    key := temporalcommon.IdempotencyKey(activity.GetInfo(ctx))

    var result SubmitResult
    err := temporalcommon.ExecuteIdempotent(ctx, store, key, &result, func() error {
        r, err := externalAPI.Submit(input, key) // truyền key cho downstream nếu hỗ trợ
        result = r
        return err
    })
    return result, err
}
```

`ExecuteIdempotent` đảm bảo phần thân chạy tối đa một lần cho mỗi key:
- retry sau khi kết quả bị mất sẽ nhận lại kết quả đã ghi, không thực thi lần nữa;
- key được giành quyền (claim) với lease, tự gia hạn khi đang chạy, nên hai lần thử đồng thời không bao giờ cùng thực thi. Claim của worker bị crash hết hạn sau `DefaultLease` (30s);
- nếu store không truy cập được thì **dừng lại (fail closed)** với lỗi retryable `IdempotencyStoreUnavailable`.

Store cho production: `temporalcommon.NewRedisIdempotencyStore(rdb, "my-service")` với bất kỳ client go-redis v9 nào (single node, Sentinel, Cluster). `IdempotencyKeyNoRetry` là alias deprecated của `IdempotencyKey`.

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

**Worker Deployment Versioning** — đặt `Config.Versioning` (`DeploymentName`, `BuildID`, behavior mặc định auto-upgrade hoặc pinned) để server định tuyến mỗi workflow tới đúng build; đưa build lên làm version hiện hành bằng `temporalcommon.SetCurrentDeploymentVersion` từ pipeline deploy. Xem [references/versioning.md](references/versioning.md).

### 6. Human Approval Gate

Tạm dừng workflow chờ người duyệt:

```go
approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
    ApprovalID:    requestID,
    Description:   "Duyệt yêu cầu có tác động lớn",
    Timeout:       48 * time.Hour,
    Approvers:     []string{"alice", "bob"}, // tuỳ chọn: chỉ những người này được duyệt
    EscalateAfter: 24 * time.Hour,           // tuỳ chọn: gọi OnEscalate một lần
    OnEscalate: func(ctx workflow.Context, req temporalcommon.ApprovalRequest) {
        _ = workflow.ExecuteActivity(temporalcommon.WithNotificationOptions(ctx),
            NotifyManagerActivity, req.ApprovalID).Get(ctx, nil)
    },
})
if err != nil {
    return err
}
if !approval.Approved {
    return temporalcommon.NewBusinessError("RequestRejected", "yêu cầu không được duyệt", nil)
}
```

Gửi quyết định từ bên ngoài workflow qua Update API. Quyết định không hợp lệ (không có cổng nào đang chờ `ApprovalID` đó, người duyệt không được phép, cổng đã có quyết định) bị từ chối ngay và không bao giờ được ghi vào history:

```go
result, err := temporalcommon.SubmitApproval(ctx, temporalClient, workflowID, temporalcommon.ApprovalResult{
    ApprovalID: requestID, Approved: true, ApproverID: "alice",
})
```

Signal qua `ApprovalSignalName` vẫn dùng được; quyết định được ghép với cổng theo `ApprovalID`. `WaitForApproval` xử lý một cổng mỗi lần — workflow có nhiều cổng thì gọi `approvals, err := temporalcommon.NewApprovals(ctx)` ở đầu workflow và `approvals.Wait(ctx, req)` cho từng cổng; quyết định tới trước khi cổng mở được giữ lại cho đúng cổng đó.

### 7. Chạy song song (fan-out)

`ExecuteParallel` cho tối đa `DefaultMaxParallelActivities` (50) activity chạy cùng lúc. Muốn đổi giới hạn (số âm = không giới hạn) hoặc dừng ngay ở lỗi đầu tiên:

```go
results, err := temporalcommon.ExecuteParallelWithOptions(ctx, calls,
    temporalcommon.ParallelOptions{MaxConcurrency: 10, FailFast: true})
```

Với `FailFast`, activity đang chạy bị huỷ và activity chưa kịp chạy trả về `ErrParallelSkipped`. Hàng nghìn phần tử thì chia lô bằng child workflow.

### 8. Workflow chạy dài (continue-as-new)

```go
for {
    if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{}) {
        state.Pending = append(state.Pending, temporalcommon.DrainSignals[Item](ctx, "items")...)
        return temporalcommon.ContinueAsNew(ctx, BatchWorkflow, state) // chờ các handler đang chạy xong
    }
    // ... xử lý phần tử tiếp theo ...
}
```

Workflow chuyển sang run mới khi server gợi ý hoặc history đạt `DefaultMaxHistoryLength` (10.000 sự kiện). Signal chưa đọc sẽ mất khi continue-as-new — hãy drain chúng vào input của run sau. Không continue-as-new khi saga còn dở.

### 9. Theo dõi SLA

```go
temporalcommon.WatchSLA(ctx, temporalcommon.SLAPolicy{
    WarnAfter:        time.Hour,
    BreachAfter:      4 * time.Hour,
    OnBreachActivity: PageOnCallActivity, // gọi một lần cho mỗi mức, kèm SLABreach
})
```

Timer bền vững ngay trong workflow báo mỗi mức đúng một lần cho mỗi workflow — dù chạy bao nhiêu worker và qua cả restart — và tăng `temporal_common_sla_breach_total{level="warn|breach"}`. Truyền `Since` để tiếp tục tính qua continue-as-new. `RegisterWorkflowWithSLA` (polling) đã deprecated.

### 10. Schedule

```go
err := temporalcommon.UpsertSchedule(ctx, engine.Client(), engine.TaskQueue(), DailyReportWorkflow, input,
    temporalcommon.ScheduleOptions{
        ScheduleID:     "daily-report",
        CronExpression: "0 6 * * *",
        CatchupWindow:  time.Hour,
    })
```

`UpsertSchedule` tạo schedule, hoặc cập nhật nó ở các lần deploy sau; schedule đang bị vận hành tạm dừng thì vẫn giữ trạng thái tạm dừng. Có thêm `PauseSchedule`, `UnpauseSchedule`, `TriggerSchedule`. `CreateSchedule` vẫn báo lỗi nếu schedule đã tồn tại.

### 11. Bảo mật

```go
keys, err := temporalcommon.NewStaticKeyProvider("2026-12", map[string][]byte{
    "2026-12": key, // 32 byte, AES-256 — lấy từ secret manager
})
engine, err := temporalcommon.New(temporalcommon.Config{
    HostPort:   "my-ns.a1b2c.tmprl.cloud:7233",
    Namespace:  "my-ns.a1b2c",
    TaskQueue:  "my-service",
    APIKey:     os.Getenv("TEMPORAL_API_KEY"), // TLS tự bật
    Encryption: keys,                          // mã hoá cả payload LẪN message lỗi
})
```

- **API key:** `APIKey`, hoặc `APIKeyFunc` để xoay vòng key khi đang chạy.
- **mTLS:** cert client và bộ CA trong `Config.TLS` được nạp lại từ đĩa khi file thay đổi, nên xoay vòng cert lẫn CA của server không cần restart.
- **Mã hoá payload:** AES-256-GCM cho từng payload, key ID nằm trong metadata. Giữ key cũ trong provider chừng nào còn history dùng nó.
- **Codec server:** `temporalcommon.NewCodecServer(CodecServerOptions{AllowedOrigins, Authorize}, NewEncryptionCodec(keys))` cho phép Web UI (qua CORS) và CLI giải mã payload với người dùng được phép.

Xem [references/security.md](references/security.md).

### 12. Giới hạn worker

```go
Worker: temporalcommon.WorkerConfig{
    MaxConcurrentActivityExecutionSize: 50,
    ActivitiesPerSecond:                20, // trong một process worker
    TaskQueueActivitiesPerSecond:       100, // toàn bộ worker của task queue, server thực thi
},
```

Bảo vệ service phía sau khỏi burst bằng `TaskQueueActivitiesPerSecond` (đúng dù chạy bao nhiêu replica) hoặc `ActivitiesPerSecond` (theo từng process). Giá trị 0 giữ mặc định.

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

### Test approval

```go
env.RegisterDelayedCallback(func() {
    env.Env().SignalWorkflow(temporalcommon.ApprovalSignalName, temporalcommon.ApprovalResult{
        ApprovalID: "req-1",
        Approved:   true,
        ApproverID: "approver@example.com",
    })
}, 1*time.Hour)
```

Test đường Update: `env.Env().UpdateWorkflow(temporalcommon.ApprovalUpdateName, "u-1", callbacks, decision)` — xem `references/testing.md`.

### Replay test

Lưu history thật của từng loại workflow trong `testdata/histories` và replay trong CI, để thay đổi nào làm hỏng các execution đang chạy sẽ làm fail build:

```go
func TestReplay(t *testing.T) {
    tctest.ReplayHistoriesFromDir(t, "testdata/histories", ProcessRequestWorkflow)
}
```

Lấy fixture bằng `tctest.ExportHistory(ctx, client, workflowID, runID, path)`. `examples/loan-disbursement/record_histories_test.go` ghi chúng từ một dev server cục bộ (`go test -tags record_histories ...`).

### Integration test

`integration/` chạy thư viện với Temporal dev server thật (tự tải về) và Redis: validator của Update, schedule, continue-as-new theo độ dài history thật, payload đã mã hoá trong history lưu trên server, graceful shutdown, metrics và Redis idempotency store.

```bash
make redis-up && make test-integration
```

Xem [CONTRIBUTING.md](CONTRIBUTING.md) để biết toàn bộ lệnh phát triển và quy trình release.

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

Khi có `OTLPEndpoint`, interceptor OpenTelemetry của Temporal được gắn tự động, nên workflow và activity sinh span mà không cần viết thêm code. Nếu bạn tự truyền interceptor tracing qua `Interceptors`, đặt `DisableTemporalTracingInterceptor` để tránh span bị trùng.

Logging: truyền bất kỳ `log.Logger` nào của Temporal vào `Config.Logger` — `log.NewStructuredLogger(slog.Logger)` từ `go.temporal.io/sdk/log`, hoặc `temporalcommon.NewZapLogger(z)`. Logger này nhận log của engine, của SDK và của workflow. Mặc định: zap production.

### Metrics được collect

| Metric | Loại | Mô tả |
|---|---|---|
| `temporal_workflow_completed` | Counter | Số workflow hoàn thành thành công |
| `temporal_workflow_failed` | Counter | Số workflow thất bại |
| `temporal_workflow_canceled` | Counter | Số workflow bị huỷ |
| `temporal_workflow_endtoend_latency` | Histogram | Thời gian workflow từ lúc bắt đầu tới khi kết thúc |
| `temporal_workflow_task_schedule_to_start_latency` | Histogram | Thời gian workflow task chờ trong hàng đợi — dấu hiệu worker quá tải |
| `temporal_workflow_task_execution_failed` | Counter | Workflow task lỗi (panic, non-determinism) |
| `temporal_activity_execution_latency` | Histogram | Thời gian thực thi activity |
| `temporal_activity_execution_failed` | Counter | Số lần thử activity bị lỗi |
| `temporal_activity_schedule_to_start_latency` | Histogram | Thời gian activity chờ trong hàng đợi — dấu hiệu worker quá tải |
| `temporal_worker_task_slots_available` | Gauge | Số slot trống của worker |
| `temporal_request` | Counter | Số RPC từ client tới server |
| `temporal_common_metric_registration_errors_total` | Counter | Metric mà thư viện không đăng ký được — cảnh báo nếu > 0 |
| `temporal_common_sla_breach_total` | Counter | Các mức SLA do `WatchSLA` báo (label `level`: `warn`, `breach`) |
| `temporal_common_saga_compensation_stuck_total` | Counter | Saga vẫn đang compensation sau ngưỡng kẹt (label `step`) |
| `temporal_common_saga_compensation_failed_total` | Counter | Bước compensation thất bại hẳn (label `step`) |
| `temporal_common_saga_past_pivot_total` | Counter | Saga thất bại sau pivot |

Tên metric giữ nguyên như Temporal SDK phát ra, tag của SDK thành label (`namespace`, `task_queue`, `workflow_type`, `activity_type`, …). Histogram tính bằng giây. Scraper dùng định dạng OpenMetrics sẽ thấy counter có hậu tố `_total`. Metric của worker chỉ có khi chạy worker thật; test environment của SDK không phát ra chúng.

---

## Cấu trúc repo

```
temporal-common/
├── temporalcommon.go         # Root facade — single import cho consuming project
├── activity/
│   ├── errors.go             # Error taxonomy (Retryable, Business, Compensation)
│   ├── idempotency.go        # IdempotencyKey (ổn định theo run)
│   ├── idempotency_store.go  # ExecuteIdempotent, store in-memory và Redis
│   └── options.go            # Retry preset (ExternalAPI, Notification, InternalService, LongRunning)
├── client/
│   ├── config.go             # Config struct với default an toàn
│   ├── options.go            # Client options: API key, xoay vòng mTLS, mã hoá, tracing
│   ├── engine.go             # Engine: facade cho Temporal client + worker
│   ├── health.go             # HealthCheck cho readiness probe
│   ├── start.go              # StartOrAttach: khởi chạy workflow idempotent
│   └── shutdown.go           # Graceful shutdown với drain timeout
├── codec/
│   └── encryption.go         # Codec AES-256-GCM, xoay vòng key, codec server
├── workflow/
│   ├── saga.go               # Saga manager: LIFO compensation, pivot point
│   ├── versioning.go         # ChangeSet API bọc workflow.GetVersion
│   ├── approval.go           # Cổng duyệt: signal + Update, approver, escalation
│   ├── parallel.go           # ExecuteParallel có giới hạn song song và fail-fast
│   ├── continueasnew.go      # ShouldContinueAsNew, ContinueAsNew, DrainSignals
│   ├── sla.go                # WatchSLA: timer SLA trong workflow
│   └── scheduler.go          # UpsertSchedule, Pause/Unpause/Trigger
├── observability/
│   ├── logging.go            # Adapter Zap → Temporal log.Logger
│   ├── metrics.go            # Prometheus MetricsHandler
│   └── tracing.go            # OTLP trace exporter setup
├── testing/
│   ├── environment.go        # TestEnvironment bọc testsuite
│   ├── mock.go               # Fluent MockActivity builder
│   ├── assertions.go         # AssertActivityCalled, AssertCompensationOrder
│   └── replay.go             # ReplayHistoriesFromDir, ExportHistory
├── examples/
│   ├── loan-disbursement/    # Ví dụ đầy đủ (domain cho vay): saga + versioning + approval + replay test
│   └── payment-saga/         # Demo saga compensation tối giản (domain thanh toán)
├── integration/              # Test với Temporal dev server và Redis thật (-tags integration)
├── .github/                  # CI, workflow release, Dependabot
├── Makefile                  # test, lint, test-integration, vuln, record-histories
└── references/
    ├── saga-pattern.md       # Chi tiết Saga manager
    ├── versioning.md         # ChangeSet API, naming convention, cleanup
    ├── retry-presets.md      # Bảng giá trị timeout/retry của từng preset
    ├── testing.md            # Hướng dẫn viết test, approval, replay test
    ├── observability.md      # Metrics, tracing, search attributes
    └── security.md           # API key, mTLS, mã hoá payload, codec server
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

    // 3. Bọc side effect bằng ExecuteIdempotent(ctx, store, iKey, &result, fn)
    // (retry nhận lại kết quả đã ghi, chặn hai lần thử chạy đồng thời)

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

    // 6. SetPivot ngay SAU khi bước pivot (không thể đảo ngược) thành công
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

## Đóng góp

Xem [CONTRIBUTING.md](CONTRIBUTING.md). Các thay đổi được ghi trong [CHANGELOG.md](CHANGELOG.md).

---

## License

[MIT](LICENSE)
