//go:build integration

package integration_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
	tctest "github.com/aupv9/temporal-common/testing"
)

// midStepActivities is a three-step saga whose second step, Charge, is still
// running when the workflow is cancelled. Charge does not heartbeat, so it
// never sees the cancellation and completes once the test releases it.
type midStepActivities struct {
	chargeStarted chan struct{}
	finishCharge  chan struct{}
	startOnce     sync.Once

	mu    sync.Mutex
	calls []string
}

func newMidStepActivities() *midStepActivities {
	return &midStepActivities{chargeStarted: make(chan struct{}), finishCharge: make(chan struct{})}
}

func (a *midStepActivities) record(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, name)
}

func (a *midStepActivities) recorded() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

func (a *midStepActivities) Reserve(context.Context) error { a.record("reserve"); return nil }
func (a *midStepActivities) Release(context.Context) error { a.record("release"); return nil }
func (a *midStepActivities) Refund(context.Context) error  { a.record("refund"); return nil }
func (a *midStepActivities) Ship(context.Context) error    { a.record("ship"); return nil }

func (a *midStepActivities) Charge(context.Context) error {
	a.startOnce.Do(func() { close(a.chargeStarted) })
	<-a.finishCharge
	a.record("charge")
	return nil
}

// sagaCancelMidStepWorkflow follows the documented saga pattern: each
// compensation is registered right after its step succeeds.
//
// Its code must not change: the histories in testdata/histories were
// recorded from it and are replayed by TestSagaCancelMidStep_Replay.
func sagaCancelMidStepWorkflow(ctx workflow.Context) error {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	saga := temporalcommon.NewSaga(ctx)
	defer saga.Compensate()

	var a *midStepActivities
	if err := workflow.ExecuteActivity(ctx, a.Reserve).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(a.Release)

	if err := workflow.ExecuteActivity(ctx, a.Charge).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(a.Refund)

	if err := workflow.ExecuteActivity(ctx, a.Ship).Get(ctx, nil); err != nil {
		return err
	}
	saga.Complete()
	return nil
}

// cancelDuringCharge starts sagaCancelMidStepWorkflow, cancels it while
// Charge is running, waits until the worker has acted on the cancellation,
// then lets Charge complete.
func cancelDuringCharge(ctx context.Context, t *testing.T, engine *temporalcommon.Engine, acts *midStepActivities, workflowID string) client.WorkflowRun {
	t.Helper()
	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: workflowID, TaskQueue: engine.TaskQueue(),
	}, sagaCancelMidStepWorkflow)
	require.NoError(t, err)

	select {
	case <-acts.chargeStarted:
	case <-ctx.Done():
		t.Fatal("charge step never started")
	}
	require.NoError(t, engine.Client().CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	require.Eventually(t, func() bool {
		return slices.Contains(eventTypes(ctx, t, run.GetID(), run.GetRunID()),
			enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED)
	}, 30*time.Second, 50*time.Millisecond, "the workflow never requested cancellation of the running step")

	close(acts.finishCharge)
	return run
}

func startMidStepEngine(t *testing.T, acts *midStepActivities) *temporalcommon.Engine {
	t.Helper()
	return startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(sagaCancelMidStepWorkflow)
		e.RegisterActivity(acts)
	})
}

// A step that completes after the workflow was cancelled must be rolled
// back: the presets wait for its outcome, so its compensation is registered
// before the saga compensates.
func TestSaga_CompensatesStepThatCompletesAfterCancellation(t *testing.T) {
	ctx := testCtx(t)
	acts := newMidStepActivities()
	engine := startMidStepEngine(t, acts)

	run := cancelDuringCharge(ctx, t, engine, acts, uniqueName(t))

	err := run.Get(ctx, nil)
	var canceled *temporal.CanceledError
	require.True(t, errors.As(err, &canceled), "workflow ends cancelled, got %v", err)
	assert.Equal(t, []string{"reserve", "charge", "refund", "release"}, acts.recorded(),
		"the charge that completed after the cancellation is refunded, then the reservation released (LIFO); ship never runs")
}

// Executions that were already running when the presets started waiting for
// cancellation must replay unchanged. The histories were recorded from
// sagaCancelMidStepWorkflow by TestRecordSagaCancelMidStepHistory:
//
//   - saga-cancel-mid-step.v0.1.0.json: with v0.1.0, before presets waited
//     for cancellation. The cancelled Charge failed at once and Release ran
//     before Charge completed (the bug: the charge was never refunded).
//   - saga-cancel-mid-step.v0.2.0.json: with v0.2.0 (Charge's outcome
//     awaited, Refund then Release), before the stuck-compensation timer.
//   - saga-cancel-mid-step.json: with the current code.
//
// Never re-record the histories of a released version (*.vX.Y.Z.json).
func TestSagaCancelMidStep_Replay(t *testing.T) {
	tctest.ReplayHistoriesFromDir(t, "testdata/histories", sagaCancelMidStepWorkflow)
}
