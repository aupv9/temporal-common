//go:build integration

package integration_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

type counterState struct {
	Count  int
	Target int
	Runs   int
}

// counterWorkflow runs one activity per step and continues as new whenever
// its real history passes a small threshold, carrying its state over.
func counterWorkflow(ctx workflow.Context, s counterState) (counterState, error) {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	s.Runs++
	var a *echoActivities
	for s.Count < s.Target {
		if err := workflow.ExecuteActivity(ctx, a.Echo, "step").Get(ctx, nil); err != nil {
			return s, err
		}
		s.Count++
		if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{MaxHistoryLength: 30}) {
			return s, temporalcommon.ContinueAsNew(ctx, counterWorkflow, s)
		}
	}
	return s, nil
}

func TestContinueAsNew_UsesRealHistoryLength(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(counterWorkflow)
		e.RegisterActivity(&echoActivities{})
	})

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, counterWorkflow, counterState{Target: 20})
	require.NoError(t, err)
	firstRunID := run.GetRunID() // Get moves the handle along the chain

	// Get follows the continue-as-new chain to the final run.
	var final counterState
	require.NoError(t, run.Get(ctx, &final))
	assert.Equal(t, 20, final.Count, "state carried across runs")
	assert.Greater(t, final.Runs, 1, "history threshold triggered continue-as-new")

	first := eventTypes(ctx, t, run.GetID(), firstRunID)
	require.NotEmpty(t, first)
	assert.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW, first[len(first)-1])
	assert.LessOrEqual(t, len(first), 40, "first run stopped near the threshold")
}
