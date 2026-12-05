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

## Logging (Zap)

The engine automatically creates a `zap.NewProduction()` logger and adapts it to Temporal's `log.Logger` interface. Temporal SDK log calls are routed through zap with structured fields.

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
