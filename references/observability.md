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

To add Temporal-specific tracing spans (workflow/activity auto-instrumentation), pass the Temporal SDK's tracing interceptor via `Config.Interceptors`:

```go
import "go.temporal.io/sdk/contrib/opentelemetry"

tracingInterceptor, _ := opentelemetry.NewTracingInterceptor(opentelemetry.TracerOptions{})
engine, _ := temporalcommon.New(temporalcommon.Config{
    Interceptors: []interceptor.ClientInterceptor{tracingInterceptor},
})
```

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
