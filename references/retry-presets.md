# Retry Presets

All presets are defined in `activity/options.go`. Never define `ActivityOptions` manually in business workflows — use these presets.

## Preset Table

| Preset | ScheduleToClose | StartToClose | Heartbeat | MaxAttempts | InitialInterval | Backoff |
|---|---|---|---|---|---|---|
| `WithExternalAPIOptions` | 5 min | 2 min | 30s | 5 | 2s | ×2, max 30s |
| `WithNotificationOptions` | 2 min | 1 min | — | 3 | 5s | ×1 (fixed) |
| `WithInternalServiceOptions` | 1 min | 30s | — | 10 | 500ms | ×2, max 10s |
| `WithLongRunningOptions` | 24 hr | 23 hr | 60s | 3 | 10s | ×2, max 5 min |

> `WithFinancialAPIOptions` is a deprecated alias of `WithExternalAPIOptions`, kept only for backward compatibility. Use the new name.

## Non-Retryable Error Types

Presets are domain-agnostic — they do not hardcode any business error codes. The only default non-retryable type is the library's own:

```
CompensationError
```

Business error codes belong to each consuming project. Errors created with `NewBusinessError(code, ...)` are already non-retryable: Temporal marks them with the `NonRetryable` flag and never retries them, whatever the preset's retry policy says. You do not need to register your codes anywhere.

If a project returns a typed **retryable** `ApplicationError` (one not created via `NewBusinessError`) and wants it not to be retried, build custom options and append the type:

```go
ctx = temporalcommon.NewOptionsBuilder().
    AddNonRetryableErrors("UpstreamRejected").
    Apply(ctx)
```

## Cancellation Waits for Running Activities

Every preset (and `OptionsBuilder.Apply`) sets `WaitForCancellation`. When the workflow is cancelled while an activity is running, the workflow waits for that activity's real outcome instead of failing it with a `CanceledError` at once:

- the activity **completes anyway** → `Get` returns its result, so the workflow registers the saga compensation and rolls it back;
- the activity **heartbeats** → it sees the cancellation, can stop early and return `ctx.Err()`;
- the activity **was not started yet** → it is cancelled immediately.

Without this, a step that finished on the worker after the cancellation was never compensated. The cost is that cancelling waits for in-flight activities: up to `StartToCloseTimeout` for one that does not heartbeat. Activities longer than ~10s should heartbeat so they react quickly.

The change is guarded by `workflow.GetVersion` with change ID `temporal-common-wait-for-activity-cancellation-2026-12` (`activity.WaitForCancellationChangeID`): an execution whose first preset call happened before the upgrade keeps the old behaviour for its whole run, so running executions replay safely; new executions record a version marker (it appears in `TemporalChangeVersion`). `OptionsBuilder.Build` has no workflow context and leaves `WaitForCancellation` unset.

## Preset Selection Guide

- **Third-party / partner API, SaaS provider, external gateway** → `WithExternalAPIOptions` (moderate retry, heartbeat required)
- **Email / SMS / push** → `WithNotificationOptions` (best-effort, never block saga)
- **Internal gRPC / HTTP service** → `WithInternalServiceOptions` (aggressive retry, fast recovery)
- **Batch jobs / data exports** → `WithLongRunningOptions` (heartbeat required, rare retry)

## Compensation Activities

Do NOT use the above presets for compensation activities. The `Saga` manager applies its own options with `MaximumAttempts: 0` (unlimited) and no `NonRetryableErrorTypes`.
