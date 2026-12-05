package workflow_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	goworkflow "go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/observability"
	tctest "github.com/yourorg/temporal-common/testing"
	"github.com/yourorg/temporal-common/workflow"
)

var slaRaised []workflow.SLABreach

func slaPageActivity(_ context.Context, b workflow.SLABreach) error {
	slaRaised = append(slaRaised, b)
	return nil
}

// slaWorkflow runs for runFor, under an SLA of warn 1h / breach 2h.
func slaWorkflow(ctx goworkflow.Context, runFor time.Duration, stopAfter time.Duration) error {
	stop := workflow.WatchSLA(ctx, workflow.SLAPolicy{
		WarnAfter:        time.Hour,
		BreachAfter:      2 * time.Hour,
		OnBreachActivity: slaPageActivity,
	})
	if stopAfter > 0 {
		if err := goworkflow.Sleep(ctx, stopAfter); err != nil {
			return err
		}
		stop()
		runFor -= stopAfter
	}
	return goworkflow.Sleep(ctx, runFor)
}

func runSLAWorkflow(t *testing.T, runFor, stopAfter time.Duration) {
	t.Helper()
	slaRaised = nil
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	env.Env().RegisterActivity(slaPageActivity)
	env.ExecuteWorkflow(slaWorkflow, runFor, stopAfter)
	require.NoError(t, env.GetError())
}

func TestWatchSLA_RaisesWarnThenBreachOnce(t *testing.T) {
	runSLAWorkflow(t, 3*time.Hour, 0)

	require.Len(t, slaRaised, 2, "each level must be raised exactly once")
	assert.Equal(t, workflow.SLALevelWarn, slaRaised[0].Level)
	assert.Equal(t, time.Hour, slaRaised[0].Elapsed)
	assert.Equal(t, workflow.SLALevelBreach, slaRaised[1].Level)
	assert.Equal(t, 2*time.Hour, slaRaised[1].Elapsed)
	assert.Equal(t, "slaWorkflow", slaRaised[1].WorkflowType)
}

func TestWatchSLA_NothingRaisedWhenWorkflowFinishesInTime(t *testing.T) {
	runSLAWorkflow(t, 30*time.Minute, 0)
	assert.Empty(t, slaRaised)
}

func TestWatchSLA_OnlyWarnWhenFinishedBetweenLevels(t *testing.T) {
	runSLAWorkflow(t, 90*time.Minute, 0)
	require.Len(t, slaRaised, 1)
	assert.Equal(t, workflow.SLALevelWarn, slaRaised[0].Level)
}

func TestWatchSLA_StopPreventsLaterLevels(t *testing.T) {
	runSLAWorkflow(t, 3*time.Hour, 90*time.Minute) // stop after the warn, before the breach
	require.Len(t, slaRaised, 1)
	assert.Equal(t, workflow.SLALevelWarn, slaRaised[0].Level)
}

func slaSinceWorkflow(ctx goworkflow.Context) error {
	// Continued from an earlier run that started 90 minutes ago.
	workflow.WatchSLA(ctx, workflow.SLAPolicy{
		WarnAfter:        time.Hour,
		BreachAfter:      2 * time.Hour,
		Since:            goworkflow.Now(ctx).Add(-90 * time.Minute),
		OnBreachActivity: slaPageActivity,
	})
	return goworkflow.Sleep(ctx, time.Hour)
}

func TestWatchSLA_SinceCountsFromOriginalStart(t *testing.T) {
	slaRaised = nil
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()
	env.Env().RegisterActivity(slaPageActivity)

	env.ExecuteWorkflow(slaSinceWorkflow)

	require.NoError(t, env.GetError())
	require.Len(t, slaRaised, 2)
	assert.Equal(t, workflow.SLALevelWarn, slaRaised[0].Level, "warn is already overdue and fires immediately")
	assert.Equal(t, 90*time.Minute, slaRaised[0].Elapsed)
	assert.Equal(t, 2*time.Hour, slaRaised[1].Elapsed, "breach fires 30 minutes into this run")
}

func slaMetricWorkflow(ctx goworkflow.Context) error {
	workflow.WatchSLA(ctx, workflow.SLAPolicy{WarnAfter: time.Minute, BreachAfter: 2 * time.Minute})
	return goworkflow.Sleep(ctx, 3*time.Minute)
}

func TestWatchSLA_EmitsBreachMetric(t *testing.T) {
	reg := prometheus.NewRegistry()
	var suite testsuite.WorkflowTestSuite
	suite.SetMetricsHandler(observability.NewPrometheusMetricsHandler(reg))
	env := suite.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(slaMetricWorkflow)
	require.NoError(t, env.GetWorkflowError())

	families, err := reg.Gather()
	require.NoError(t, err)
	levels := map[string]float64{}
	for _, f := range families {
		if f.GetName() != workflow.SLABreachMetric {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "level" {
					levels[l.GetValue()] += m.GetCounter().GetValue()
				}
			}
		}
	}
	assert.Equal(t, map[string]float64{"warn": 1, "breach": 1}, levels,
		"metrics found: %s", metricNames(families))
}

func metricNames(families []*dto.MetricFamily) string {
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	return strings.Join(names, ",")
}
