package activity_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/aupv9/temporal-common/activity"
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

// waitForCancellationWorkflow reports the WaitForCancellation setting that a
// preset (or OptionsBuilder.Apply) puts on the context.
func waitForCancellationWorkflow(ctx workflow.Context, preset string) (bool, error) {
	if preset == "builder" {
		ctx = activity.NewOptionsBuilder().Apply(ctx)
	} else {
		ctx = presets[preset](ctx)
	}
	return workflow.GetActivityOptions(ctx).WaitForCancellation, nil
}

// New executions wait for a running activity's outcome when cancelled, so a
// step that completes anyway is still compensated. Executions that started
// before the change keep the old behaviour; the replay fixtures in
// integration/testdata/histories cover that side.
func TestPresets_NewExecutionsWaitForActivityCancellation(t *testing.T) {
	names := []string{"builder"}
	for name := range presets {
		names = append(names, name)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(waitForCancellationWorkflow)

			env.ExecuteWorkflow(waitForCancellationWorkflow, name)

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			var wait bool
			require.NoError(t, env.GetWorkflowResult(&wait))
			assert.True(t, wait)
		})
	}
}

func TestOptionsBuilder_Build_LeavesWaitForCancellationUnset(t *testing.T) {
	assert.False(t, activity.NewOptionsBuilder().Build().WaitForCancellation,
		"Build has no workflow context to version the setting with")
}
