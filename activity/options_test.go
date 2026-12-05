package activity_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/activity"
)

// projectOnlyCode is a business error code that appears in no list inside the
// library — it stands for any code a consuming project defines on its own.
const projectOnlyCode = "ProjectSpecificRule"

var (
	businessCalls atomic.Int32
	flakyCalls    atomic.Int32
)

func projectBusinessErrorActivity(_ context.Context) error {
	businessCalls.Add(1)
	return activity.NewBusinessError(projectOnlyCode, "rejected by a project-defined rule", nil)
}

func flakyActivity(_ context.Context) error {
	if flakyCalls.Add(1) == 1 {
		return activity.NewRetryableError("transient failure", nil)
	}
	return nil
}

var presets = map[string]func(workflow.Context) workflow.Context{
	"external":     activity.WithExternalAPIOptions,
	"financial":    activity.WithFinancialAPIOptions, // deprecated alias
	"notification": activity.WithNotificationOptions,
	"internal":     activity.WithInternalServiceOptions,
	"longRunning":  activity.WithLongRunningOptions,
}

var activities = map[string]interface{}{
	"business": projectBusinessErrorActivity,
	"flaky":    flakyActivity,
}

func presetWorkflow(ctx workflow.Context, preset, act string) error {
	ctx = presets[preset](ctx)
	return workflow.ExecuteActivity(ctx, activities[act]).Get(ctx, nil)
}

func runPresetWorkflow(t *testing.T, preset, act string) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(presetWorkflow)
	env.RegisterActivity(projectBusinessErrorActivity)
	env.RegisterActivity(flakyActivity)

	env.ExecuteWorkflow(presetWorkflow, preset, act)
	require.True(t, env.IsWorkflowCompleted())
	return env.GetWorkflowError()
}

// A business code the library has never heard of must still stop retries:
// non-retryability comes from NewBusinessError, not from a preset's code list.
func TestPresets_ProjectDefinedBusinessCodeIsNotRetried(t *testing.T) {
	for name := range presets {
		t.Run(name, func(t *testing.T) {
			businessCalls.Store(0)

			err := runPresetWorkflow(t, name, "business")

			require.Error(t, err)
			assert.True(t, activity.IsBusinessError(err, projectOnlyCode))
			assert.Equal(t, int32(1), businessCalls.Load(), "business error must not be retried")
		})
	}
}

func TestExternalAPIOptions_RetryableErrorIsRetried(t *testing.T) {
	flakyCalls.Store(0)

	err := runPresetWorkflow(t, "external", "flaky")

	require.NoError(t, err)
	assert.Equal(t, int32(2), flakyCalls.Load(), "first attempt fails, second succeeds")
}
