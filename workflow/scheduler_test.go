package workflow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/temporal"
	goworkflow "go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/workflow"
)

func scheduledReportWorkflow(_ goworkflow.Context, _ string) error { return nil }

type scheduleMocks struct {
	client *mocks.Client
	sched  *mocks.ScheduleClient
	handle *mocks.ScheduleHandle
}

func newScheduleMocks(t *testing.T) scheduleMocks {
	m := scheduleMocks{client: &mocks.Client{}, sched: &mocks.ScheduleClient{}, handle: &mocks.ScheduleHandle{}}
	m.client.On("ScheduleClient").Return(m.sched)
	t.Cleanup(func() {
		m.sched.AssertExpectations(t)
		m.handle.AssertExpectations(t)
	})
	return m
}

var dailyReport = workflow.ScheduleOptions{ScheduleID: "daily-report", CronExpression: "0 6 * * *"}

func TestUpsertSchedule_CreatesWhenMissing(t *testing.T) {
	m := newScheduleMocks(t)
	var created client.ScheduleOptions
	m.sched.On("Create", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { created = args.Get(1).(client.ScheduleOptions) }).
		Return(m.handle, nil).Once()

	err := workflow.UpsertSchedule(context.Background(), m.client, "reports", scheduledReportWorkflow, "input", dailyReport)

	require.NoError(t, err)
	assert.Equal(t, "daily-report", created.ID)
	assert.Equal(t, []string{"0 6 * * *"}, created.Spec.CronExpressions)
	assert.Equal(t, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP, created.Overlap, "default overlap must be SKIP")
	action := created.Action.(*client.ScheduleWorkflowAction)
	assert.Equal(t, "reports", action.TaskQueue)
	assert.Equal(t, "daily-report", action.ID, "workflow IDs must be prefixed with the schedule ID")
	m.sched.AssertNotCalled(t, "GetHandle", mock.Anything, mock.Anything)
}

func TestUpsertSchedule_UpdatesExistingAndKeepsPausedState(t *testing.T) {
	m := newScheduleMocks(t)
	m.sched.On("Create", mock.Anything, mock.Anything).Return(nil, temporal.ErrScheduleAlreadyRunning).Once()
	m.sched.On("GetHandle", mock.Anything, "daily-report").Return(m.handle).Once()

	var updated *client.ScheduleUpdate
	m.handle.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		opts := args.Get(1).(client.ScheduleUpdateOptions)
		current := client.Schedule{
			Spec:   &client.ScheduleSpec{CronExpressions: []string{"0 5 * * *"}},
			Action: &client.ScheduleWorkflowAction{TaskQueue: "old-queue"},
			State:  &client.ScheduleState{Paused: true, Note: "paused by ops"},
		}
		var err error
		updated, err = opts.DoUpdate(client.ScheduleUpdateInput{Description: client.ScheduleDescription{Schedule: current}})
		require.NoError(t, err)
	}).Return(nil).Once()

	opts := dailyReport
	opts.CatchupWindow = 10 * time.Minute
	opts.OverlapPolicy = enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE
	err := workflow.UpsertSchedule(context.Background(), m.client, "reports", scheduledReportWorkflow, "input", opts)

	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, []string{"0 6 * * *"}, updated.Schedule.Spec.CronExpressions, "spec must be replaced")
	assert.Equal(t, "reports", updated.Schedule.Action.(*client.ScheduleWorkflowAction).TaskQueue)
	assert.Equal(t, enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE, updated.Schedule.Policy.Overlap)
	assert.Equal(t, 10*time.Minute, updated.Schedule.Policy.CatchupWindow)
	assert.True(t, updated.Schedule.State.Paused, "a redeploy must not unpause a schedule ops paused")
}

func TestUpsertSchedule_OtherCreateErrorIsReturned(t *testing.T) {
	m := newScheduleMocks(t)
	m.sched.On("Create", mock.Anything, mock.Anything).Return(nil, errors.New("permission denied")).Once()

	err := workflow.UpsertSchedule(context.Background(), m.client, "reports", scheduledReportWorkflow, "input", dailyReport)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	m.sched.AssertNotCalled(t, "GetHandle", mock.Anything, mock.Anything)
}

func TestSchedule_InvalidOptionsRejectedBeforeCallingServer(t *testing.T) {
	cases := map[string]workflow.ScheduleOptions{
		"missing ID":             {CronExpression: "0 6 * * *"},
		"no cron nor interval":   {ScheduleID: "x"},
		"both cron and interval": {ScheduleID: "x", CronExpression: "0 6 * * *", Interval: time.Hour},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			m := newScheduleMocks(t)
			require.Error(t, workflow.UpsertSchedule(context.Background(), m.client, "q", scheduledReportWorkflow, nil, opts))
			require.Error(t, workflow.CreateSchedule(context.Background(), m.client, "q", scheduledReportWorkflow, nil, opts))
			m.sched.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
		})
	}
}

func TestCreateSchedule_FailsWhenScheduleExists(t *testing.T) {
	m := newScheduleMocks(t)
	m.sched.On("Create", mock.Anything, mock.Anything).Return(nil, temporal.ErrScheduleAlreadyRunning).Once()

	err := workflow.CreateSchedule(context.Background(), m.client, "reports", scheduledReportWorkflow, "input", dailyReport)

	require.ErrorIs(t, err, temporal.ErrScheduleAlreadyRunning)
}

func TestPauseUnpauseTriggerSchedule(t *testing.T) {
	m := newScheduleMocks(t)
	m.sched.On("GetHandle", mock.Anything, "daily-report").Return(m.handle)
	m.handle.On("Pause", mock.Anything, client.SchedulePauseOptions{Note: "incident 42"}).Return(nil).Once()
	m.handle.On("Unpause", mock.Anything, client.ScheduleUnpauseOptions{Note: "resolved"}).Return(nil).Once()
	m.handle.On("Trigger", mock.Anything, client.ScheduleTriggerOptions{}).Return(nil).Once()

	ctx := context.Background()
	require.NoError(t, workflow.PauseSchedule(ctx, m.client, "daily-report", "incident 42"))
	require.NoError(t, workflow.UnpauseSchedule(ctx, m.client, "daily-report", "resolved"))
	require.NoError(t, workflow.TriggerSchedule(ctx, m.client, "daily-report"))
}
