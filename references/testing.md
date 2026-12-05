# Testing Guide

## Three Required Test Types

Every feature must have all three:

### 1. Unit Test — pure logic, no Temporal

```go
func TestIdempotencyKey(t *testing.T) {
    info := activity.Info{
        WorkflowExecution: workflow.Execution{ID: "wf-1", RunID: "run-1"},
        ActivityID: "act-1",
        Attempt:    2,
    }
    // Stable across attempts, unique per run.
    assert.Equal(t, "wf-1/run-1/act-1", activity.IdempotencyKey(info))
}
```

### 2. Workflow Test — TestEnvironment, cover all paths

```go
func TestProcessRequest_HappyPath(t *testing.T) {
    env := testing.NewTestEnvironment(t)
    defer env.Cleanup()

    env.MockActivity(ValidateInputActivity).Return(ValidationResult{Valid: true}, nil)
    env.MockActivity(ReserveActivity).Return(ReserveResult{ReservationID: "rsv-1"}, nil)
    env.MockActivity(CommitActivity).Return(CommitResult{ID: "cmt-1"}, nil)
    env.MockActivity(NotifyActivity).Return(nil).Maybe()

    env.ExecuteWorkflow(ProcessRequestWorkflow, RequestInput{
        RequestID: "req-1", RequesterID: "u-1",
    })

    env.AssertWorkflowCompleted(t)
    env.AssertActivityCalled(t, CommitActivity)
}
```

### 3. Failure Scenario Test — compensation, crash, duplicate

```go
func TestProcessRequest_CommitFails_ReleasesReservation(t *testing.T) {
    env := testing.NewTestEnvironment(t)
    defer env.Cleanup()
    env.TrackCompensations()

    env.MockActivity(ValidateInputActivity).Return(ValidationResult{Valid: true}, nil)
    env.MockActivity(ReserveActivity).Return(ReserveResult{ReservationID: "rsv-1"}, nil)
    env.MockActivity(CommitActivity).ReturnError(errors.New("downstream timeout"))
    env.MockActivity(ReleaseActivity).Return(nil)

    env.ExecuteWorkflow(ProcessRequestWorkflow, RequestInput{
        RequestID: "req-1", RequesterID: "u-1",
    })

    env.AssertWorkflowFailed(t, "downstream timeout")
    env.AssertCompensationOrder(t, ReleaseActivity)
    env.AssertActivityNotCalled(t, NotifyActivity)
}
```

## Testing Approvals

Use `RegisterDelayedCallback` to deliver the decision mid-workflow — by signal:

```go
env.RegisterDelayedCallback(func() {
    env.Env().SignalWorkflow(temporalcommon.ApprovalSignalName, temporalcommon.ApprovalResult{
        ApprovalID: "req-1",
        Approved:   true,
        ApproverID: "approver@example.com",
    })
}, 1*time.Hour)
```

or by Update, checking that invalid decisions are rejected:

```go
type updateCallbacks struct{ rejectErr, completeErr error }
func (u *updateCallbacks) Accept()                          {}
func (u *updateCallbacks) Reject(err error)                 { u.rejectErr = err }
func (u *updateCallbacks) Complete(_ interface{}, err error) { u.completeErr = err }

cb := &updateCallbacks{}
env.RegisterDelayedCallback(func() {
    env.Env().UpdateWorkflow(temporalcommon.ApprovalUpdateName, "u-1", cb,
        temporalcommon.ApprovalResult{ApprovalID: "req-1", Approved: true, ApproverID: "mallory"})
}, time.Hour)
// ... after ExecuteWorkflow: require.Error(t, cb.rejectErr) when mallory is not in Approvers
```

## Replay Tests

A workflow change that is not guarded by `ChangeSet` / `workflow.GetVersion` breaks executions that are already running. Unit and workflow tests cannot see this; replaying real histories can:

```go
func TestReplay(t *testing.T) {
    tctest.ReplayHistoriesFromDir(t, "testdata/histories", MyWorkflow)
}
```

- Keep a few histories per workflow type, covering the main paths (happy path, compensation, approval…).
- Capture them from a real cluster with `tctest.ExportHistory(ctx, client, workflowID, runID, path)` or `temporal workflow show --output json`. Scrub host names and sensitive data before committing.
- `examples/loan-disbursement/record_histories_test.go` records fixtures from a local dev server (`testsuite.StartDevServer`): `go test -tags record_histories -run TestRecordHistories ./examples/loan-disbursement/`. `integration/record_histories_test.go` does the same for the library's own fixtures (`make record-histories` runs both).
- A library change that alters workflow behaviour keeps a fixture recorded with the previous release (e.g. `integration/testdata/histories/saga-cancel-mid-step.v0.2.0.json`), renaming the current one before re-recording; never re-record those.
- When replay fails after an intended change, add a version guard — do not just re-record. Re-record only once old executions have drained and the guard is removed.

## Integration Tests

The SDK test environment does not run Update validators against a server, does not support schedules, reports a history length of 0, never stores payloads and has no real worker. `integration/` (build tag `integration`) covers those against a Temporal dev server started once per package with `testsuite.StartDevServer`, plus a real Redis:

| Test | Proves |
|---|---|
| `TestEngine_RunsWorkflowAndExportsSDKMetrics` | SDK metrics reach `/metrics` with labels |
| `TestStartOrAttach_AgainstRealServer` | Attach while running; no re-run after completion |
| `TestShutdown_LetsInFlightActivityFinish` | `ShutdownTimeout` drains in-flight activities |
| `TestSaga_CompensatesOnCancellation` | Cancelling a workflow runs its compensations |
| `TestSaga_CompensatesStepThatCompletesAfterCancellation` | A step still running when the workflow is cancelled is compensated if it completes |
| `TestSagaCancelMidStep_Replay` | Histories from v0.1.0, v0.2.0 and the current code replay (library behaviour changes are versioned) |
| `TestVersioning_WorkflowsRunOnTheCurrentBuild` | `Config.Versioning`: workflows run on the current build, auto-upgrade and pinned |
| `TestLogger_ReceivesEngineSDKAndWorkflowLogs` | `Config.Logger` gets engine, SDK and `workflow.GetLogger` logs |
| `TestWorkerRateLimit_ThrottlesActivities` | `WorkerConfig.ActivitiesPerSecond` reaches the worker |
| `TestApproval_UpdateValidatorRejectsBeforeHistory` | Rejected decisions never reach history |
| `TestUpsertSchedule_CreateUpdatePauseTrigger` | Upsert on redeploy keeps a paused schedule paused |
| `TestContinueAsNew_UsesRealHistoryLength` | Continue-as-new triggers on real history and carries state |
| `TestEncryption_*` | No plaintext payloads or failure messages in stored history |
| `TestRedisStore_*`, `TestExecuteIdempotent_ConcurrentAttemptsRunOnceWithRedis` | Lua owner checks, lease expiry, one side effect under concurrency |

```bash
make redis-up            # docker run redis:7-alpine on :6379
make test-integration    # REDIS_ADDR=localhost:6379 INTEGRATION_REQUIRE_REDIS=1 go test -tags integration ./integration/
```

Conventions: every test uses its own task queue and IDs (`uniqueName(t)`), runs its own `Engine` (`startEngine`), and Redis tests use a unique key prefix that is deleted afterwards. Without `REDIS_ADDR` the Redis tests skip, unless `INTEGRATION_REQUIRE_REDIS=1` (set in CI).

## How AssertCompensationOrder Works

`TrackCompensations()` installs an `OnActivityStarted` listener that records every activity name in execution order into `te.compensationOrder`. `AssertCompensationOrder` keeps only the executions of the activities you pass (forward steps and DLQ sinks are ignored) and verifies they ran in exactly that order and number.

Because Temporal test execution is synchronous (no goroutines), the order is deterministic and matches the LIFO order of `saga.AddCompensation` calls.

## Failure Scenario Checklist

- [ ] Activity returns retryable error → Temporal retries, workflow eventually succeeds
- [ ] Activity returns business error → workflow fails immediately, no retry
- [ ] A step (or the pivot itself) fails before `SetPivot()` → full compensation in LIFO order
- [ ] A step fails after `SetPivot()` → pre-pivot steps NOT compensated, DLQ gets a `PastPivot` event
- [ ] Workflow cancelled mid-saga → compensation still runs (`env.Env().CancelWorkflow` via `RegisterDelayedCallback`)
- [ ] Compensation fails permanently → DLQ handler called, remaining steps still compensated
- [ ] Activity retried after its completion was lost → `ExecuteIdempotent` returns the recorded result, side effect runs once
- [ ] Two attempts of the same activity run concurrently → side effect runs once
- [ ] Approval decision for another gate / from a non-approver → ignored (signal) or rejected (Update)
- [ ] Workflow runs past its SLA → `WatchSLA` raises each level once
- [ ] Workflow code changed → replay tests against recorded histories still pass
- [ ] Duplicate execution (same workflowID) → idempotency key prevents double-processing
- [ ] Approval timeout → workflow returns `ApprovalResult{TimedOut: true}`
