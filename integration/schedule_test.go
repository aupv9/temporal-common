//go:build integration

package integration_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	temporalcommon "github.com/aupv9/temporal-common"
)

func TestUpsertSchedule_CreateUpdatePauseTrigger(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(echoWorkflow)
		e.RegisterActivity(&echoActivities{})
	})
	c := engine.Client()
	id := uniqueName(t)
	t.Cleanup(func() { _ = temporalcommon.DeleteSchedule(ctx, c, id) })

	opts := temporalcommon.ScheduleOptions{ScheduleID: id, Interval: time.Hour}
	require.NoError(t, temporalcommon.UpsertSchedule(ctx, c, engine.TaskQueue(), echoWorkflow, "tick", opts))

	desc, err := c.ScheduleClient().GetHandle(ctx, id).Describe(ctx)
	require.NoError(t, err)
	require.Len(t, desc.Schedule.Spec.Intervals, 1)
	assert.Equal(t, time.Hour, desc.Schedule.Spec.Intervals[0].Every)

	// A paused schedule stays paused when a redeploy upserts a new spec.
	require.NoError(t, temporalcommon.PauseSchedule(ctx, c, id, "maintenance"))
	opts.Interval = 2 * time.Hour
	require.NoError(t, temporalcommon.UpsertSchedule(ctx, c, engine.TaskQueue(), echoWorkflow, "tick", opts),
		"upserting an existing schedule must not fail")

	desc, err = c.ScheduleClient().GetHandle(ctx, id).Describe(ctx)
	require.NoError(t, err)
	require.Len(t, desc.Schedule.Spec.Intervals, 1)
	assert.Equal(t, 2*time.Hour, desc.Schedule.Spec.Intervals[0].Every, "spec updated")
	assert.True(t, desc.Schedule.State.Paused, "paused state preserved")
	assert.Equal(t, "maintenance", desc.Schedule.State.Note)

	require.NoError(t, temporalcommon.UnpauseSchedule(ctx, c, id, "done"))
	require.NoError(t, temporalcommon.TriggerSchedule(ctx, c, id))

	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		d, err := c.ScheduleClient().GetHandle(ctx, id).Describe(ctx)
		if !assert.NoError(col, err) {
			return
		}
		assert.False(col, d.Schedule.State.Paused)
		assert.GreaterOrEqual(col, d.Info.NumActions, 1, "trigger started a run")
	}, 20*time.Second, 200*time.Millisecond)
}
