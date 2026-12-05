# Observability

## Metrics (Prometheus)

Enable via `Config.Metrics.Enabled = true`. Metrics are registered on a private `prometheus.Registry` instance.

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
| `temporal_common_saga_compensation_stuck_total` | Counter | Sagas still compensating after `WithCompensationStuckAfter` (default 15 min) — a step keeps failing (label `step`) |
| `temporal_common_saga_compensation_failed_total` | Counter | Compensation steps that failed permanently and went to the DLQ handler (label `step`) |
| `temporal_common_saga_past_pivot_total` | Counter | Sagas that failed after their pivot and need forward recovery |

Names are exactly those the Temporal SDK emits, with its tags as labels (`namespace`, `task_queue`, `workflow_type`, `activity_type`, …). Histograms are in seconds. Scrapers using the OpenMetrics format see counters with a `_total` suffix. Worker metrics come from a real worker; the SDK test environment does not emit them.

## Tracing (OpenTelemetry)

Enable via `Config.Tracing.OTLPEndpoint = "localhost:4317"`. Sets up a global `TracerProvider` that exports spans to an OTLP collector.

```go
engine, _ := temporalcommon.New(temporalcommon.Config{
    Tracing: observability.TracingConfig{
        OTLPEndpoint:   "otel-collector:4317",
        ServiceName:    "my-service",
        ServiceVersion: "1.2.0",
        Insecure:       false,
    },
})
```

The Temporal OpenTelemetry interceptor (`go.temporal.io/sdk/contrib/opentelemetry`) is added automatically, so starting a workflow, running it, and every activity produce spans (`StartWorkflow:`, `RunWorkflow:`, `RunActivity:` …) linked into one trace, with no extra code. Interceptors passed in `Config.Interceptors` run first. If one of them is already a tracing interceptor, set `Config.DisableTemporalTracingInterceptor = true` to avoid duplicate spans.

## Logging

`Config.Logger` takes any Temporal `log.Logger`; it receives the engine's logs, the SDK's (worker, client) and those written with `workflow.GetLogger` / `activity.GetLogger`. Without it, the engine creates a `zap.NewProduction()` logger (JSON to stderr). `engine.Logger()` returns the logger in use.

```go
// log/slog
Logger: log.NewStructuredLogger(slog.New(slog.NewJSONHandler(os.Stdout, nil))), // go.temporal.io/sdk/log
// an existing zap logger
Logger: temporalcommon.NewZapLogger(zapLogger),
```

Key log events emitted by temporal-common:
- Worker started / stopped — INFO
- Saga compensation started — INFO per step
- Compensation step failed — ERROR with `sagaID`, `step`, `error`
- Approval timed out — WARN with `approvalID`, `timeout`

## Search Attributes

Workflows should set search attributes for operational visibility:

```go
workflow.UpsertSearchAttributes(ctx, map[string]interface{}{
    "EntityID": input.EntityID,
    "Stage":    "PROCESSING",
})
```

Recommended attribute names (register in Temporal namespace before use):
- `EntityID` (Keyword) — the main identifier the workflow operates on
- `Stage` (Keyword): INIT → VALIDATED → AWAITING_APPROVAL → PROCESSING → COMPLETED

## SLA alerting

`temporalcommon.WatchSLA` raises `warn` / `breach` from durable timers inside each workflow — exactly once per workflow and level, regardless of the number of workers — and increments `temporal_common_sla_breach_total`. Alert on it, e.g.:

```promql
sum by (workflow_type) (increase(temporal_common_sla_breach_total{level="breach"}[5m])) > 0
```

For completed workflows, `temporal_workflow_endtoend_latency` (histogram) gives the duration distribution per workflow type.

## Saga alerting

Compensation activities retry without limit, so a saga whose rollback keeps failing would otherwise wait silently. `Saga.Compensate` reports, through the replay-safe workflow metrics handler and an error log:

- **stuck** — compensation still running `WithCompensationStuckAfter` after it started (default 15 minutes; `<= 0` disables), once per saga, with the step it is blocked on. Compensation keeps retrying; fix the downstream cause.
- **failed** — a compensation step failed permanently (non-retryable error) and was reported to the DLQ handler: its side effect was not rolled back.
- **past pivot** — the saga failed after its pivot and needs forward recovery.

```promql
sum by (workflow_type, step) (increase(temporal_common_saga_compensation_stuck_total[10m])) > 0
sum by (workflow_type, step) (increase(temporal_common_saga_compensation_failed_total[10m])) > 0
sum by (workflow_type) (increase(temporal_common_saga_past_pivot_total[10m])) > 0
```

The stuck check adds one durable timer to a compensating saga. It is guarded by `workflow.GetVersion` (`temporal-common-saga-compensation-stuck-timer-2026-12`), so sagas that were already compensating when you upgrade finish without it.
