# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until v1.0.0, minor
versions may contain breaking changes; they are always listed under
**Breaking**.

## [Unreleased]

## [0.4.0] - 2026-12-06

### Breaking

- Removed the APIs deprecated in v0.1.0, from the facade and from the
  `client` / `activity` packages. The replacements behave the same and do not
  change workflow histories:
  - `Engine.RegisterWorkflowWithSLA`, `SLAConfig`, `SLABreachEvent` (the
    polling SLA monitor) — register the workflow with `RegisterWorkflow` and
    call `WatchSLA` inside it.
  - `WithFinancialAPIOptions` — use `WithExternalAPIOptions`.
  - `IdempotencyKeyNoRetry` — use `IdempotencyKey`.
- The `testing` package's `NewTestEnvironment` and `Assert*` helpers take
  `testing.TB` instead of `*testing.T`. Tests that pass a `*testing.T`
  compile unchanged; the helpers now also work in benchmarks and fuzz tests.

### Added

- CI compares the exported API with the last release (`make api-check`,
  gorelease): an incompatible change must be listed under **Breaking**, and
  the release workflow rejects a version that does not bump the minor version
  (major from v1.0.0) for one.
- CI fails when the unit-test coverage of the library packages drops below
  85% (`make cover`).
- Examples on pkg.go.dev: the order saga and its compensations, payload
  encryption and error classification run as tests; the Engine, idempotency,
  approvals, parallel execution, SLA, continue-as-new, schedules and the
  codec server are shown in context.

### Fixed

- `NewRetryableError` dropped its cause: the SDK's `NewApplicationError`
  takes details, not a cause, so the cause was serialized as a detail
  (usually as `{}`), `errors.Is` / `errors.As` did not find it and the
  Temporal UI did not show it. It is now the error's cause. The idempotency
  errors (`IdempotencyStoreUnavailable`, `IdempotencyInProgress`) had the same
  problem. Causes now reach the workflow and the Web UI; with
  `Config.Encryption` they are encrypted like the rest of the failure.

## [0.3.0] - 2026-12-06

### Added

- Saga alerting: `temporal_common_saga_compensation_stuck_total` when a
  saga is still compensating `WithCompensationStuckAfter` after it started
  (default 15 minutes; a step keeps failing), plus
  `temporal_common_saga_compensation_failed_total` and
  `temporal_common_saga_past_pivot_total`. The stuck check adds one durable
  timer to compensating sagas, guarded by `workflow.GetVersion`
  (`temporal-common-saga-compensation-stuck-timer-2026-12`): sagas already
  compensating when you upgrade finish without it.
- `Config.Logger` accepts any Temporal `log.Logger` (slog through
  `log.NewStructuredLogger`, zap through `NewZapLogger`) for the engine's,
  the SDK's and workflows' logs; `Engine.Logger` returns it.
- `WorkerConfig.ActivitiesPerSecond` (per worker) and
  `TaskQueueActivitiesPerSecond` (per task queue, enforced by the server),
  `MaxConcurrentWorkflowTaskExecutionSize` and
  `MaxConcurrentLocalActivityExecutionSize`.
- Worker Deployment Versioning: `Config.Versioning` (deployment name, build
  ID, default behavior auto-upgrade or pinned),
  `Engine.RegisterWorkflowWithOptions` for per-workflow behavior, and
  `SetCurrentDeploymentVersion` for deploy pipelines.
- `NewCodecServer` with CORS for the Temporal Web UI (`AllowedOrigins`) and
  an `Authorize` hook.

### Changed

- With `TLSConfig.CAFile`, the CA bundle is reloaded from disk when it
  changes, so the server CA can be rotated without restarting. The library
  verifies server certificates itself on each handshake against the current
  bundle (chain, server-auth usage, validity and server name — `ServerName`
  or the host of `HostPort`). `New` now fails when no server name can be
  determined.
- `New` rejects `Config.Versioning` with only one of `DeploymentName` /
  `BuildID`, and negative rate limits.

## [0.2.0] - 2026-12-05

### Changed

- The activity presets and `OptionsBuilder.Apply` set `WaitForCancellation`:
  cancelling a workflow waits for its running activities to finish (or to
  acknowledge the cancellation through a heartbeat) instead of failing them
  at once. Cancellation can take up to the activity's `StartToCloseTimeout`
  when it does not heartbeat. Guarded by `workflow.GetVersion`
  (`temporal-common-wait-for-activity-cancellation-2026-12`): executions
  that used a preset before upgrading keep the old behaviour, new ones
  record a version marker.

### Fixed

- A saga step still running when the workflow was cancelled was never
  compensated: the workflow got a `CanceledError` right away, skipped
  `AddCompensation`, and the step's side effect remained after it completed
  on the worker. The step's real outcome is now awaited, so it is rolled
  back. `ExecuteParallel` with `FailFast` likewise reports activities that
  completed after the cancellation as succeeded.

## [0.1.0] - 2026-12-05

First tagged release. Earlier code was only available as untagged commits
under the placeholder module path; the list below is what changed for anyone
who used those commits.

### Breaking

- Module path is now `github.com/aupv9/temporal-common` (was
  `github.com/yourorg/temporal-common`). Update imports.
- Go 1.26 or newer is required (Temporal Go SDK v1.52).
- `Saga.SetPivot` must be called **after** the pivot step succeeds. A later
  failure no longer rolls back the steps before the pivot; it compensates the
  steps after it and reports a `PastPivot` event (with `SkippedSteps`) to the
  DLQ handler for forward recovery.
- `IdempotencyKey` is `{WorkflowID}/{RunID}/{ActivityID}`, stable across
  retries. `IdempotencyStore` gains `Acquire`, `Extend` and `Release`.
  `NewRedisIdempotencyStore` takes a go-redis v9 client; `RedisClient` and
  `ErrRedisNil` are removed.
- `StartOrAttach` uses `REJECT_DUPLICATE` and never re-runs a finished
  workflow ID; it reports `AlreadyRunning` or `AlreadyClosed`.
- Exported metric names are the names the SDK emits (e.g.
  `temporal_workflow_completed`), with SDK tags as labels.
- `ExecuteParallel` runs at most 50 activities at a time (was unbounded).
- `WaitForApproval` ignores decisions addressed to another `ApprovalID`.
- When tracing is configured, the Temporal OpenTelemetry interceptor is added
  automatically. Projects that pass their own tracing interceptor must set
  `DisableTemporalTracingInterceptor` to avoid duplicate spans.

### Added

- Approvals: decisions matched by `ApprovalID`, `Approvers` allow-list,
  escalation (`EscalateAfter` / `OnEscalate`), `NewApprovals` for several
  gates, and `SubmitApproval` over the workflow Update API — invalid decisions
  are rejected synchronously and never reach history.
- `ExecuteParallelWithOptions` with `MaxConcurrency` and `FailFast`.
- Continue-as-new helpers: `ShouldContinueAsNew`, `ContinueAsNew` (waits for
  running handlers) and `DrainSignals`.
- `WatchSLA`: warn/breach levels from durable timers inside the workflow,
  counted in `temporal_common_sla_breach_total`.
- Schedules: `UpsertSchedule` (safe on every deploy, keeps a paused schedule
  paused), overlap policy, `CatchupWindow`, `PauseOnFailure`, and
  `PauseSchedule` / `UnpauseSchedule` / `TriggerSchedule`.
- Security: `Config.APIKey` / `APIKeyFunc` (Temporal Cloud), mTLS client
  certificates reloaded from disk on rotation, AES-256-GCM payload encryption
  with key rotation (`Config.Encryption`, also covering failure messages and
  stack traces), and a codec server handler for the Temporal UI/CLI.
- Replay testing: `ReplayHistoriesFromDir`, `ReplayHistoryFile`,
  `ExportHistory`, with recorded histories for the loan-disbursement example.
- Integration test suite (`-tags integration`) against a Temporal dev server
  and Redis.
- CI (lint, unit tests on the minimum and latest Go, integration tests,
  govulncheck), a tag-driven release workflow and Dependabot.
- `WithExternalAPIOptions` (generic name for the external-API retry preset).

### Fixed

- A cancelled workflow now runs its saga compensations and DLQ handler
  (they ran on the cancelled context, so nothing was compensated).
- `ExecuteIdempotent` claims the key with an owner-scoped, renewed lease, so
  concurrent attempts execute the side effect once; store errors fail the
  attempt (retryable) instead of being ignored.
- Graceful shutdown waits up to `ShutdownTimeout` for in-flight activities
  (it was passed nowhere, so activities were cut off on every deploy).
- Metrics were registered under names the SDK never emits and stayed at zero.
- The metrics HTTP server sets `ReadHeaderTimeout`.
- `AssertCompensationOrder` ignores activities that are not listed.

### Deprecated

- `WithFinancialAPIOptions` — use `WithExternalAPIOptions`.
- `IdempotencyKeyNoRetry` — use `IdempotencyKey`.
- `RegisterWorkflowWithSLA` / `SLAConfig` — use `WatchSLA` inside the workflow.

### Security

- Upgraded the Temporal Go SDK (v1.28 → v1.52), gRPC, golang.org/x/net and
  OpenTelemetry, resolving vulnerabilities reported by govulncheck in code
  paths the library uses (gRPC transport, OTel resource detection).
