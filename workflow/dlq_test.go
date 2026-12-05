package workflow_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tctest "github.com/yourorg/temporal-common/testing"
	"github.com/yourorg/temporal-common/workflow"
	"go.temporal.io/sdk/temporal"
	goworkflow "go.temporal.io/sdk/workflow"
)

// ---------------------------------------------------------------------------
// Stub activities for DLQ tests
// ---------------------------------------------------------------------------

func forwardStepActivity(_ context.Context) error    { return nil }
func compensationOKActivity(_ context.Context) error { return nil }
func compensationFailActivity(_ context.Context) error {
	return errors.New("release API permanently down")
}
func dlqSinkActivity(_ context.Context, _ workflow.CompensationFailureEvent) error { return nil }

// ---------------------------------------------------------------------------
// Test workflows
// ---------------------------------------------------------------------------

// sagaDLQWorkflow: one forward step, compensation fails → DLQ handler fires.
func sagaDLQWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})

	dlqHandler := workflow.NewActivityDLQHandler(dlqSinkActivity)
	saga := workflow.NewSaga(ctx, workflow.WithDLQHandler(dlqHandler))
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationFailActivity)

	return errors.New("forward step 2 failed — trigger compensation")
}

// sagaNoDLQWorkflow: no DLQ handler — backward-compat regression test.
func sagaNoDLQWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})

	saga := workflow.NewSaga(ctx) // no options
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationFailActivity)

	return errors.New("trigger compensation")
}

// sagaMultiFailWorkflow: two compensation steps both fail → DLQ fired twice.
func sagaMultiFailWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})

	dlqHandler := workflow.NewActivityDLQHandler(dlqSinkActivity)
	saga := workflow.NewSaga(ctx, workflow.WithDLQHandler(dlqHandler))
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationFailActivity)
	saga.AddCompensation(compensationFailActivity)

	return errors.New("trigger compensation")
}

// sagaHappyDLQWorkflow: completes successfully — DLQ handler must NOT be called.
func sagaHappyDLQWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})

	dlqHandler := workflow.NewActivityDLQHandler(dlqSinkActivity)
	saga := workflow.NewSaga(ctx, workflow.WithDLQHandler(dlqHandler))
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationOKActivity)
	saga.Complete()
	return nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestSaga_DLQHandler_CalledOnCompensationFailure(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(compensationFailActivity).ReturnError(errors.New("release API down"))
	env.MockActivity(dlqSinkActivity).Return(nil)

	env.ExecuteWorkflow(sagaDLQWorkflow)

	// Workflow must fail (forward step 2 failed).
	env.AssertWorkflowFailed(t, "")
	// DLQ sink must have been called.
	env.AssertActivityCalled(t, dlqSinkActivity)
}

func TestSaga_DLQHandler_NotCalledOnSuccess(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	// compensationOKActivity is registered but saga.Complete() prevents it from running.
	env.MockActivity(compensationOKActivity).Return(nil).Maybe()

	env.ExecuteWorkflow(sagaHappyDLQWorkflow)

	env.AssertWorkflowCompleted(t)
	env.AssertActivityNotCalled(t, dlqSinkActivity)
}

func TestSaga_DLQHandler_CalledForEachFailedStep(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	// Both compensation steps fail — DLQ sink should be called twice.
	env.MockActivity(compensationFailActivity).ReturnError(errors.New("release down")).Times(2)
	env.MockActivity(dlqSinkActivity).Return(nil).Times(2)

	env.ExecuteWorkflow(sagaMultiFailWorkflow)

	env.AssertWorkflowFailed(t, "")
	env.AssertActivityCalled(t, dlqSinkActivity)
}

func TestSaga_NoDLQHandler_BackwardCompat(t *testing.T) {
	// Without a DLQ handler, compensation failure is only logged — no panic.
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(compensationFailActivity).ReturnError(errors.New("fail"))

	env.ExecuteWorkflow(sagaNoDLQWorkflow)

	// Workflow must still fail (forward step failed), but no DLQ sink involved.
	env.AssertWorkflowFailed(t, "")
	env.AssertActivityNotCalled(t, dlqSinkActivity)
}

func TestSaga_DLQHandler_EventFieldsCorrect(t *testing.T) {
	var capturedEvent workflow.CompensationFailureEvent
	var called atomic.Bool

	// Custom in-process DLQ handler for field inspection.
	type captureDLQ struct{}
	// We cannot easily use an in-process handler in Temporal test env because
	// DLQ handler calls workflow.ExecuteActivity. Instead, verify via mock args.
	// This test uses ActivityDLQHandler and inspects what was passed to the sink.

	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(compensationFailActivity).ReturnError(errors.New("external API down"))
	env.MockActivity(dlqSinkActivity).RunFn(func(_ context.Context, evt workflow.CompensationFailureEvent) error {
		capturedEvent = evt
		called.Store(true)
		return nil
	})

	env.ExecuteWorkflow(sagaDLQWorkflow)

	require.True(t, called.Load(), "DLQ sink must have been called")
	assert.NotEmpty(t, capturedEvent.SagaID, "SagaID must be set")
	assert.NotEmpty(t, capturedEvent.StepName, "StepName must be set")
	assert.Contains(t, capturedEvent.ErrorMessage, "external API down", "ErrorMessage must contain original error")
	assert.False(t, capturedEvent.OccurredAt.IsZero(), "OccurredAt must be set")
}

func TestSaga_DLQHandler_RemainingStepsExecuteAfterDLQFailure(t *testing.T) {
	// Even if DLQ sink itself fails (sink activity error), remaining
	// compensation steps must still execute.
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(compensationFailActivity).ReturnError(errors.New("fail")).Times(2)
	// DLQ sink also fails — must not block the second compensation step.
	env.MockActivity(dlqSinkActivity).ReturnError(errors.New("dlq sink down")).Times(2)

	env.ExecuteWorkflow(sagaMultiFailWorkflow)

	env.AssertWorkflowFailed(t, "")
	// Both compensation steps and both DLQ sink calls must have been attempted.
	env.AssertActivityCalled(t, compensationFailActivity)
	env.AssertActivityCalled(t, dlqSinkActivity)
}

// sagaPastPivotDLQWorkflow: one compensatable step, pivot committed, then the
// saga fails → the DLQ handler must receive a PastPivot event and the
// pre-pivot compensation must NOT run.
func sagaPastPivotDLQWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})
	saga := workflow.NewSaga(ctx, workflow.WithDLQHandler(workflow.NewActivityDLQHandler(dlqSinkActivity)))
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationOKActivity)
	saga.SetPivot()

	return errors.New("post-pivot step failed")
}

func TestSaga_DLQHandler_PastPivotEventReported(t *testing.T) {
	var captured workflow.CompensationFailureEvent
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(dlqSinkActivity).RunFn(func(_ context.Context, evt workflow.CompensationFailureEvent) error {
		captured = evt
		return nil
	})

	env.ExecuteWorkflow(sagaPastPivotDLQWorkflow)

	env.AssertWorkflowFailed(t, "post-pivot step failed")
	env.AssertActivityNotCalled(t, compensationOKActivity)
	require.Equal(t, 1, env.ActivityCallCount(dlqSinkActivity), "exactly one forward-recovery event")
	assert.True(t, captured.PastPivot)
	assert.Equal(t, "saga-pivot", captured.StepName)
	assert.Equal(t, 1, captured.StepIndex)
	require.Len(t, captured.SkippedSteps, 1)
	assert.Contains(t, captured.SkippedSteps[0], "compensationOKActivity")
	assert.Contains(t, captured.ErrorMessage, "forward recovery required")
}

func TestSaga_DLQHandler_PastPivotSinkFailure_DoesNotBlockWorkflow(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(dlqSinkActivity).ReturnError(temporal.NewNonRetryableApplicationError("sink down", "SinkDown", nil))

	env.ExecuteWorkflow(sagaPastPivotDLQWorkflow)

	env.AssertWorkflowFailed(t, "post-pivot step failed")
	env.AssertActivityNotCalled(t, compensationOKActivity)
}

// sagaCancelledDLQWorkflow: compensation fails permanently while the workflow
// is being cancelled → the DLQ sink must still run (disconnected context).
func sagaCancelledDLQWorkflow(ctx goworkflow.Context) error {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Second,
	})
	saga := workflow.NewSaga(ctx, workflow.WithDLQHandler(workflow.NewActivityDLQHandler(dlqSinkActivity)))
	defer saga.Compensate()

	if err := goworkflow.ExecuteActivity(ctx, forwardStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(compensationFailActivity)

	return goworkflow.Sleep(ctx, time.Hour) // cancelled here
}

func TestSaga_DLQHandler_CalledWhenWorkflowCancelled(t *testing.T) {
	var captured workflow.CompensationFailureEvent
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.MockActivity(forwardStepActivity).Return(nil)
	env.MockActivity(compensationFailActivity).
		ReturnError(temporal.NewNonRetryableApplicationError("release rejected", "ReleaseRejected", nil))
	env.MockActivity(dlqSinkActivity).RunFn(func(_ context.Context, evt workflow.CompensationFailureEvent) error {
		captured = evt
		return nil
	})
	env.RegisterDelayedCallback(env.Env().CancelWorkflow, time.Minute)

	env.ExecuteWorkflow(sagaCancelledDLQWorkflow)

	env.AssertWorkflowFailed(t, "canceled")
	require.Equal(t, 1, env.ActivityCallCount(compensationFailActivity), "compensation must run despite cancellation")
	require.Equal(t, 1, env.ActivityCallCount(dlqSinkActivity), "DLQ sink must run despite cancellation")
	assert.False(t, captured.PastPivot)
	assert.Contains(t, captured.ErrorMessage, "release rejected")
}
