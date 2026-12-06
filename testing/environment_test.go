package testing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	goworkflow "go.temporal.io/sdk/workflow"

	tctest "github.com/aupv9/temporal-common/testing"
	wf "github.com/aupv9/temporal-common/workflow"
)

// A small order saga: reserve → charge → ship, compensated by refund and
// release.
func reserveActivity(_ context.Context, orderID string) (string, error) { return "rsv-" + orderID, nil }
func chargeActivity(context.Context, string) error                      { return nil }
func shipActivity(context.Context, string) error                        { return nil }
func releaseActivity(context.Context, string) error                     { return nil }
func refundActivity(context.Context, string) error                      { return nil }

func orderWorkflow(ctx goworkflow.Context, orderID string) (string, error) {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	saga := wf.NewSaga(ctx)
	defer saga.Compensate()

	var reservation string
	if err := goworkflow.ExecuteActivity(ctx, reserveActivity, orderID).Get(ctx, &reservation); err != nil {
		return "", err
	}
	saga.AddCompensation(releaseActivity, reservation)
	if err := goworkflow.ExecuteActivity(ctx, chargeActivity, orderID).Get(ctx, nil); err != nil {
		return "", err
	}
	saga.AddCompensation(refundActivity, orderID)
	if err := goworkflow.ExecuteActivity(ctx, shipActivity, orderID).Get(ctx, nil); err != nil {
		return "", err
	}
	saga.Complete()
	return reservation, nil
}

func newOrderEnv(t testing.TB) *tctest.TestEnvironment {
	env := tctest.NewTestEnvironment(t)
	for _, a := range []interface{}{reserveActivity, chargeActivity, shipActivity, releaseActivity, refundActivity} {
		env.Env().RegisterActivity(a)
	}
	return env
}

// runOrder executes the saga; failShip makes the last step fail.
func runOrder(t testing.TB, failShip bool) *tctest.TestEnvironment {
	env := newOrderEnv(t)
	env.TrackCompensations()
	if failShip {
		env.MockActivity(shipActivity).ReturnError(errors.New("carrier rejected"))
	}
	env.ExecuteWorkflow(orderWorkflow, "o-1")
	return env
}

func TestEnvironment_HappyPath(t *testing.T) {
	env := newOrderEnv(t)
	env.MockActivity(reserveActivity).Return("rsv-mocked", nil).Once()

	env.ExecuteWorkflow(orderWorkflow, "o-1")

	env.AssertWorkflowCompleted(t)
	var got string
	require.NoError(t, env.GetResult(&got))
	assert.Equal(t, "rsv-mocked", got)
	env.AssertActivityCalled(t, chargeActivity)
	env.AssertActivityNotCalled(t, releaseActivity)
	assert.Equal(t, 1, env.ActivityCallCount(shipActivity))
	assert.Zero(t, env.ActivityCallCount(refundActivity))
	assert.Contains(t, env.String(), "reserveActivity")
	env.Cleanup()
}

func TestEnvironment_CompensationOrder(t *testing.T) {
	env := runOrder(t, true)

	env.AssertWorkflowFailed(t, "carrier rejected")
	env.AssertCompensationOrder(t, refundActivity, releaseActivity)
	env.Cleanup()
}

func TestMockActivity_ReturnErrorZeroesOtherResults(t *testing.T) {
	env := newOrderEnv(t)
	env.MockActivity(reserveActivity).ReturnError(errors.New("out of stock"))

	env.ExecuteWorkflow(orderWorkflow, "o-1")

	env.AssertWorkflowFailed(t, "out of stock")
	env.AssertActivityNotCalled(t, chargeActivity)
	env.AssertActivityNotCalled(t, releaseActivity)
}

func TestMockActivity_MatchersRunFnTimesAndMaybe(t *testing.T) {
	env := newOrderEnv(t)
	var charged []string
	env.MockActivity(chargeActivity, mock.Anything, "o-1").RunFn(func(_ context.Context, orderID string) error {
		charged = append(charged, orderID)
		return nil
	}).Times(1)
	env.MockActivity(refundActivity).Return(nil).Maybe() // never called: Cleanup must not complain

	env.ExecuteWorkflow(orderWorkflow, "o-1")

	env.AssertWorkflowCompleted(t)
	assert.Equal(t, []string{"o-1"}, charged)
	env.Cleanup()
}

func TestCleanup_ReportsUnmetExpectations(t *testing.T) {
	rec := &recordingTB{TB: t}
	env := newOrderEnv(rec)
	env.MockActivity(refundActivity).Return(nil).Once() // the happy path never refunds

	env.ExecuteWorkflow(orderWorkflow, "o-1")
	env.AssertWorkflowCompleted(t)
	env.Cleanup()

	assert.True(t, rec.failed, "an expected activity that never ran must fail the test")
}

// The assertions must fail when their condition does not hold, and only then.
func TestAssertions_ReportFailures(t *testing.T) {
	completed, failed := runOrder(t, false), runOrder(t, true)

	cases := []struct {
		name      string
		assertion func(testing.TB)
		fails     bool
	}{
		{"called: yes", func(tb testing.TB) { completed.AssertActivityCalled(tb, chargeActivity) }, false},
		{"called: no", func(tb testing.TB) { completed.AssertActivityCalled(tb, releaseActivity) }, true},
		{"not called: yes", func(tb testing.TB) { completed.AssertActivityNotCalled(tb, releaseActivity) }, false},
		{"not called: no", func(tb testing.TB) { completed.AssertActivityNotCalled(tb, chargeActivity) }, true},
		{"completed: yes", func(tb testing.TB) { completed.AssertWorkflowCompleted(tb) }, false},
		{"completed: no", func(tb testing.TB) { failed.AssertWorkflowCompleted(tb) }, true},
		{"failed: no", func(tb testing.TB) { completed.AssertWorkflowFailed(tb, "") }, true},
		{"failed: other message", func(tb testing.TB) { failed.AssertWorkflowFailed(tb, "out of stock") }, true},
		{"order: right", func(tb testing.TB) { failed.AssertCompensationOrder(tb, refundActivity, releaseActivity) }, false},
		{"order: reversed", func(tb testing.TB) { failed.AssertCompensationOrder(tb, releaseActivity, refundActivity) }, true},
		{"order: extra step", func(tb testing.TB) {
			failed.AssertCompensationOrder(tb, refundActivity, releaseActivity, refundActivity)
		}, true},
		{"order: none ran", func(tb testing.TB) { completed.AssertCompensationOrder(tb, refundActivity) }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingTB{TB: t}
			tc.assertion(rec)
			assert.Equal(t, tc.fails, rec.failed)
		})
	}
}

func decisionWorkflow(ctx goworkflow.Context) (string, error) {
	var decision string
	goworkflow.GetSignalChannel(ctx, "decision").Receive(ctx, &decision)
	return decision, nil
}

func TestEnvironment_DelayedCallbackDeliversSignal(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow("decision", "approved")
	}, time.Hour)

	env.ExecuteWorkflow(decisionWorkflow)

	var got string
	require.NoError(t, env.GetResult(&got))
	assert.Equal(t, "approved", got)
	assert.NoError(t, env.GetError())
}
