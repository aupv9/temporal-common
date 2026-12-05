package workflow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	goworkflow "go.temporal.io/sdk/workflow"

	tctest "github.com/yourorg/temporal-common/testing"
	"github.com/yourorg/temporal-common/workflow"
)

func canStepActivity(_ context.Context, i int) (int, error) { return i, nil }

type canState struct {
	Processed int
	Pending   []string
}

// canBatchWorkflow processes a batch of items, then drains pending signals and
// continues as new with its state. (The SDK test environment does not track
// history length, so the threshold itself is unit-tested separately.)
func canBatchWorkflow(ctx goworkflow.Context, state canState) (canState, error) {
	ctx = goworkflow.WithActivityOptions(ctx, goworkflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	for i := 0; i < 5; i++ {
		var out int
		if err := goworkflow.ExecuteActivity(ctx, canStepActivity, state.Processed).Get(ctx, &out); err != nil {
			return state, err
		}
		state.Processed++
	}
	state.Pending = append(state.Pending, workflow.DrainSignals[string](ctx, "items")...)
	return state, workflow.ContinueAsNew(ctx, canBatchWorkflow, state)
}

func TestContinueAsNew_CarriesStateAndDrainedSignals(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	env.Env().RegisterActivity(canStepActivity)
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow("items", "a")
		env.Env().SignalWorkflow("items", "b")
	}, 0)

	env.ExecuteWorkflow(canBatchWorkflow, canState{Processed: 10})

	var can *goworkflow.ContinueAsNewError
	require.True(t, errors.As(env.GetError(), &can), "workflow must continue as new, got %v", env.GetError())
	assert.Equal(t, "canBatchWorkflow", can.WorkflowType.Name)

	var next canState
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(can.Input, &next))
	assert.Equal(t, 15, next.Processed)
	assert.Equal(t, []string{"a", "b"}, next.Pending, "buffered signals must be carried into the next run")
}

func TestShouldContinueAsNew_FalseForShortHistory(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	env.Env().RegisterActivity(canStepActivity)

	env.ExecuteWorkflow(func(ctx goworkflow.Context) (bool, error) {
		return workflow.ShouldContinueAsNew(ctx, workflow.ContinueAsNewOptions{}), nil
	})

	var should bool
	require.NoError(t, env.GetResult(&should))
	assert.False(t, should)
}

func TestDrainSignals_ReturnsBufferedSignalsInOrder(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow("items", "first")
		env.Env().SignalWorkflow("items", "second")
	}, time.Minute)

	env.ExecuteWorkflow(func(ctx goworkflow.Context) ([]string, error) {
		if err := goworkflow.Sleep(ctx, time.Hour); err != nil {
			return nil, err
		}
		return workflow.DrainSignals[string](ctx, "items"), nil
	})

	var got []string
	require.NoError(t, env.GetResult(&got))
	assert.Equal(t, []string{"first", "second"}, got)
}

// canHandlerWorkflow continues as new while an update handler is still
// running; ContinueAsNew must wait for the handler to finish first.
func canHandlerWorkflow(ctx goworkflow.Context) error {
	if err := goworkflow.SetUpdateHandler(ctx, "slow", func(ctx goworkflow.Context) (string, error) {
		return "done", goworkflow.Sleep(ctx, time.Hour)
	}); err != nil {
		return err
	}
	if err := goworkflow.Sleep(ctx, time.Minute); err != nil {
		return err
	}
	return workflow.ContinueAsNew(ctx, canHandlerWorkflow)
}

type canUpdateCallbacks struct {
	completed bool
	err       error
}

func (c *canUpdateCallbacks) Accept()                           {}
func (c *canUpdateCallbacks) Reject(err error)                  { c.err = err }
func (c *canUpdateCallbacks) Complete(_ interface{}, err error) { c.completed, c.err = true, err }

func TestContinueAsNew_WaitsForInFlightHandlers(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	cb := &canUpdateCallbacks{}
	env.RegisterDelayedCallback(func() {
		env.Env().UpdateWorkflow("slow", "u-1", cb)
	}, time.Second)

	env.ExecuteWorkflow(canHandlerWorkflow)

	var can *goworkflow.ContinueAsNewError
	require.True(t, errors.As(env.GetError(), &can), "got %v", env.GetError())
	assert.True(t, cb.completed, "the update must finish before the workflow continues as new")
	require.NoError(t, cb.err)
}
