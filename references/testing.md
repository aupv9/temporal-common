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

## Testing the Approval Signal

Use `RegisterDelayedCallback` to inject the signal mid-workflow:

```go
env.RegisterDelayedCallback(func() {
    env.Env().SignalWorkflow(temporalcommon.ApprovalSignalName, temporalcommon.ApprovalResult{
        Approved:   true,
        ApproverID: "approver@example.com",
    })
}, 1*time.Hour)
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
- [ ] Duplicate execution (same workflowID) → idempotency key prevents double-processing
- [ ] Approval timeout → workflow returns `ApprovalResult{TimedOut: true}`
