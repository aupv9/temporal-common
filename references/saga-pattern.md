# Saga Pattern

## Overview

The `Saga` manager implements the distributed saga pattern with **LIFO compensation** and **pivot point** support. It is safe to use inside Temporal workflows (single-threaded coroutine model — no mutex needed).

## Core API

```go
saga := temporalcommon.NewSaga(ctx)
defer saga.Compensate()               // rolls back all steps if not completed

saga.AddCompensation(Rollback, args)  // register after each successful step
saga.SetPivot()                       // call right AFTER the irreversible step succeeds
saga.Complete()                       // prevent rollback on success path
```

## LIFO Rollback Order

Compensations execute in reverse registration order:

```
Forward:                 A → B → C
Compensation on failure: C → B → A
```

Compensation runs on a **disconnected context**, so it also runs when the workflow is cancelled. If the cancellation arrives while a step is running, the presets wait for that step's outcome (see `retry-presets.md`): a step that completes anyway returns success, its `AddCompensation` runs, and it is rolled back with the others; the next step is never started. A step that is the last one before `Complete()` and finishes after the cancellation completes the saga normally — check `ctx.Err()` before `Complete()` if a late cancellation should still roll back. Termination and workflow execution/run timeouts kill the workflow without running any code — stop a saga by cancelling it, never by terminating it, and avoid short workflow timeouts on saga workflows.

## Pivot Point

The pivot is the saga's irreversible step (e.g. data sent to a third party). Call `SetPivot()` immediately **after** the pivot step succeeds — never before it, or a failing pivot would skip the rollback it needs.

```
A → B → P (pivot) → SetPivot() → D → E

Fails in A, B or P  → compensate LIFO: B → A            (full rollback)
Fails in D or E     → A, B are NOT compensated           (forward recovery)
                      compensations added after the pivot still run (LIFO)
                      DLQ handler gets CompensationFailureEvent{PastPivot: true, SkippedSteps: [...]}
```

```go
saga.AddCompensation(ReleaseActivity, id)             // before pivot — undone if the pivot fails
if err := commit(ctx); err != nil { return err }      // pivot failed → full rollback
saga.SetPivot()                                       // pivot committed — can only move forward
saga.AddCompensation(CleanupActivity, id)             // after pivot — still runs on a later failure
```

Rolling back pre-pivot steps after the pivot committed would leave the system inconsistent (e.g. releasing a reservation after the money already left). Steps after the pivot should be retriable until they succeed; if one fails permanently, an operator completes the saga using the `PastPivot` event.

## Compensation Activity Contract

All compensation activities **must**:
1. Be **idempotent** — safe to call multiple times with the same input
2. Never return `NewBusinessError` — business errors are non-retryable and will block the saga forever
3. Use **heartbeats** for operations > 10s

The saga runs compensation activities with `MaximumAttempts: 0` (unlimited retries) and a 1-hour `StartToCloseTimeout`.

## Alerting

Compensation steps retry without limit. If the rollback is still running 15 minutes after it started (`WithCompensationStuckAfter` to change), the saga increments `temporal_common_saga_compensation_stuck_total` and logs an error naming the step it is blocked on; permanent compensation failures and failures after the pivot have their own counters. See `observability.md` for alert rules.

```go
saga := temporalcommon.NewSaga(ctx,
    temporalcommon.WithDLQHandler(dlq),
    temporalcommon.WithCompensationStuckAfter(30*time.Minute),
)
```

## Failure Handling

If a compensation activity fails permanently (workflow terminated / context cancelled), the saga:
1. Logs a `CompensationError` with `sagaID` and `step` fields
2. Continues compensating remaining steps (does not short-circuit)
3. Returns the `CompensationError` as the workflow's terminal error

This triggers human intervention via alerting on `CompensationError` type.

## Usage in Tests

```go
env := testing.NewTestEnvironment(t)
env.TrackCompensations()

env.MockActivity(ReserveActivity).Return(ReserveResult{ReservationID: "rsv-1"}, nil)
env.MockActivity(CommitActivity).ReturnError(errors.New("downstream service down"))
env.MockActivity(ReleaseActivity).Return(nil)

env.ExecuteWorkflow(ProcessRequestWorkflow, input)

env.AssertWorkflowFailed(t, "downstream service down")
env.AssertCompensationOrder(t, ReleaseActivity)
```
