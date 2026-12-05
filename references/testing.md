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
- [ ] Duplicate execution (same workflowID) → idempotency key prevents double-processing
- [ ] Approval timeout → workflow returns `ApprovalResult{TimedOut: true}`
