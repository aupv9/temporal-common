package workflow_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	goworkflow "go.temporal.io/sdk/workflow"

	"github.com/aupv9/temporal-common/activity"
	"github.com/aupv9/temporal-common/observability"
	"github.com/aupv9/temporal-common/workflow"
)

// slowRollbackActivity fails with a retryable error until its 10th attempt.
// With the saga's compensation backoff (5s doubling, capped at 5m) the
// attempts span about 20 minutes, longer than DefaultCompensationStuckAfter.
func slowRollbackActivity(ctx context.Context) error {
	if sdkactivity.GetInfo(ctx).Attempt < 10 {
		return activity.NewRetryableError("downstream unavailable", nil)
	}
	return nil
}

func quickRollbackActivity(context.Context) error { return nil }

func brokenRollbackActivity(context.Context) error {
	return activity.NewBusinessError("ReservationLocked", "cannot release a locked reservation", nil)
}

func failingStepActivity(context.Context) error {
	return activity.NewBusinessError("Rejected", "step rejected", nil)
}

// alertSagaWorkflow runs step A, registers rollback, then fails at step B so
// the saga compensates. pivot sets the pivot after step A.
func alertSagaWorkflow(ctx goworkflow.Context, rollback string, stuckAfter time.Duration, pivot bool) error {
	var opts []workflow.SagaOption
	if stuckAfter >= 0 {
		opts = append(opts, workflow.WithCompensationStuckAfter(stuckAfter))
	}
	s := workflow.NewSaga(ctx, opts...)
	defer s.Compensate()
	ctx = goworkflow.WithActivityOptions(ctx, activityOptions)

	if err := goworkflow.ExecuteActivity(ctx, stepAActivity).Get(ctx, nil); err != nil {
		return err
	}
	if pivot {
		s.SetPivot()
	}
	s.AddCompensation(map[string]interface{}{
		"slow":   slowRollbackActivity,
		"quick":  quickRollbackActivity,
		"broken": brokenRollbackActivity,
	}[rollback])

	if err := goworkflow.ExecuteActivity(ctx, failingStepActivity).Get(ctx, nil); err != nil {
		return err
	}
	s.Complete()
	return nil
}

// runAlertSaga runs alertSagaWorkflow with a Prometheus registry attached
// and returns the registry. stuckAfter < 0 keeps the default threshold.
func runAlertSaga(t *testing.T, rollback string, stuckAfter time.Duration, pivot bool) (*prometheus.Registry, *testsuite.TestWorkflowEnvironment) {
	t.Helper()
	reg := prometheus.NewRegistry()
	var suite testsuite.WorkflowTestSuite
	suite.SetMetricsHandler(observability.NewPrometheusMetricsHandler(reg))
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(alertSagaWorkflow)
	for _, a := range []interface{}{stepAActivity, failingStepActivity, slowRollbackActivity, quickRollbackActivity, brokenRollbackActivity} {
		env.RegisterActivity(a)
	}

	env.ExecuteWorkflow(alertSagaWorkflow, rollback, stuckAfter, pivot)

	require.True(t, env.IsWorkflowCompleted())
	require.True(t, activity.IsBusinessError(env.GetWorkflowError(), "Rejected"), "got %v", env.GetWorkflowError())
	return reg, env
}

// sagaCounter returns the counter's value per "step" label, keyed by the
// step name's last path element.
func sagaCounter(t *testing.T, reg *prometheus.Registry, name string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "step" {
					step := l.GetValue()
					values[step[strings.LastIndex(step, ".")+1:]] += m.GetCounter().GetValue()
				}
			}
		}
	}
	return values
}

func TestSaga_ReportsStuckCompensationOnce(t *testing.T) {
	reg, _ := runAlertSaga(t, "slow", -1, false)

	assert.Equal(t, map[string]float64{"slowRollbackActivity": 1}, sagaCounter(t, reg, workflow.SagaCompensationStuckMetric),
		"reported once, on the step that keeps failing; compensation still completes afterwards")
	assert.Empty(t, sagaCounter(t, reg, workflow.SagaCompensationFailedMetric))
}

func TestSaga_CompensationFinishingInTimeIsNotStuck(t *testing.T) {
	reg, _ := runAlertSaga(t, "quick", -1, false)

	assert.Empty(t, sagaCounter(t, reg, workflow.SagaCompensationStuckMetric))
}

func TestSaga_CompensationStuckThresholdIsConfigurable(t *testing.T) {
	t.Run("longer than the retries", func(t *testing.T) {
		reg, _ := runAlertSaga(t, "slow", time.Hour, false)
		assert.Empty(t, sagaCounter(t, reg, workflow.SagaCompensationStuckMetric))
	})
	t.Run("disabled", func(t *testing.T) {
		reg, _ := runAlertSaga(t, "slow", 0, false)
		assert.Empty(t, sagaCounter(t, reg, workflow.SagaCompensationStuckMetric))
	})
}

func TestSaga_PermanentCompensationFailureIsCounted(t *testing.T) {
	reg, _ := runAlertSaga(t, "broken", -1, false)

	assert.Equal(t, map[string]float64{"brokenRollbackActivity": 1}, sagaCounter(t, reg, workflow.SagaCompensationFailedMetric))
	assert.Empty(t, sagaCounter(t, reg, workflow.SagaCompensationStuckMetric))
}

func TestSaga_FailureAfterPivotIsCounted(t *testing.T) {
	reg, _ := runAlertSaga(t, "quick", -1, true)

	assert.Equal(t, map[string]float64{"saga-pivot": 1}, sagaCounter(t, reg, workflow.SagaPastPivotMetric))
}
