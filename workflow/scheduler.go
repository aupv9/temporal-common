package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// ScheduleOptions configures a Temporal Schedule for recurring workflow execution.
type ScheduleOptions struct {
	// ScheduleID is a unique identifier for the schedule. Required. It is also
	// the prefix of the started workflows' IDs.
	ScheduleID string

	// CronExpression is a standard cron string, e.g. "0 9 * * MON-FRI".
	// Mutually exclusive with Interval.
	CronExpression string

	// Interval triggers the workflow every fixed duration, e.g. 15*time.Minute.
	// Mutually exclusive with CronExpression.
	Interval time.Duration

	// StartTime constrains when the schedule begins firing. Zero = immediately.
	StartTime time.Time

	// EndTime constrains when the schedule stops firing. Zero = no end.
	EndTime time.Time

	// TaskQueue overrides the Engine's default task queue for this schedule.
	TaskQueue string

	// WorkflowExecutionTimeout caps total execution time for each triggered run.
	WorkflowExecutionTimeout time.Duration

	// OverlapPolicy decides what happens when a run is due while the previous
	// one is still running. Zero value = SKIP (the new run is skipped).
	OverlapPolicy enumspb.ScheduleOverlapPolicy

	// CatchupWindow is how far back missed runs (e.g. during a server outage)
	// are still started. Zero = server default (1 year) — set it explicitly for
	// jobs that must not run late in bulk.
	CatchupWindow time.Duration

	// PauseOnFailure pauses the schedule when a run fails, so a broken job
	// does not keep failing on every tick.
	PauseOnFailure bool
}

// CreateSchedule registers a recurring workflow schedule with the Temporal
// server. It fails if a schedule with the same ID already exists — use
// UpsertSchedule in service startup code so redeploys apply changes instead.
// Default overlap policy is Skip (new run is skipped if previous is still running).
//
// Example:
//
//	err := workflow.CreateSchedule(ctx, engine.Client(), "my-queue", DailyReportWorkflow,
//	    DailyReportInput{},
//	    temporalcommon.ScheduleOptions{
//	        ScheduleID:     "daily-report",
//	        CronExpression: "0 6 * * *",
//	    },
//	)
func CreateSchedule(
	ctx context.Context,
	c client.Client,
	taskQueue string,
	workflowFn interface{},
	workflowArgs interface{},
	opts ScheduleOptions,
) error {
	created, err := buildSchedule(taskQueue, workflowFn, workflowArgs, opts)
	if err != nil {
		return err
	}
	if _, err := c.ScheduleClient().Create(ctx, created); err != nil {
		return fmt.Errorf("create schedule %q: %w", opts.ScheduleID, err)
	}
	return nil
}

// UpsertSchedule creates the schedule, or — if it already exists — updates its
// spec, action and policies to match opts. Safe to call on every deploy.
// The schedule's paused/running state and remaining actions are preserved.
func UpsertSchedule(
	ctx context.Context,
	c client.Client,
	taskQueue string,
	workflowFn interface{},
	workflowArgs interface{},
	opts ScheduleOptions,
) error {
	desired, err := buildSchedule(taskQueue, workflowFn, workflowArgs, opts)
	if err != nil {
		return err
	}
	_, err = c.ScheduleClient().Create(ctx, desired)
	if err == nil {
		return nil
	}
	if !errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
		return fmt.Errorf("upsert schedule %q: %w", opts.ScheduleID, err)
	}

	handle := c.ScheduleClient().GetHandle(ctx, opts.ScheduleID)
	err = handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			s := in.Description.Schedule
			spec := desired.Spec
			s.Spec = &spec
			s.Action = desired.Action
			s.Policy = &client.SchedulePolicies{
				Overlap:        desired.Overlap,
				CatchupWindow:  desired.CatchupWindow,
				PauseOnFailure: desired.PauseOnFailure,
			}
			return &client.ScheduleUpdate{Schedule: &s}, nil
		},
	})
	if err != nil {
		return fmt.Errorf("upsert schedule %q: update existing: %w", opts.ScheduleID, err)
	}
	return nil
}

// PauseSchedule stops a schedule from starting new runs. note is recorded on
// the schedule (who paused it and why).
func PauseSchedule(ctx context.Context, c client.Client, scheduleID, note string) error {
	if err := c.ScheduleClient().GetHandle(ctx, scheduleID).Pause(ctx, client.SchedulePauseOptions{Note: note}); err != nil {
		return fmt.Errorf("pause schedule %q: %w", scheduleID, err)
	}
	return nil
}

// UnpauseSchedule resumes a paused schedule.
func UnpauseSchedule(ctx context.Context, c client.Client, scheduleID, note string) error {
	if err := c.ScheduleClient().GetHandle(ctx, scheduleID).Unpause(ctx, client.ScheduleUnpauseOptions{Note: note}); err != nil {
		return fmt.Errorf("unpause schedule %q: %w", scheduleID, err)
	}
	return nil
}

// TriggerSchedule starts one run right now, outside the schedule's spec,
// applying the schedule's overlap policy.
func TriggerSchedule(ctx context.Context, c client.Client, scheduleID string) error {
	if err := c.ScheduleClient().GetHandle(ctx, scheduleID).Trigger(ctx, client.ScheduleTriggerOptions{}); err != nil {
		return fmt.Errorf("trigger schedule %q: %w", scheduleID, err)
	}
	return nil
}

func buildSchedule(taskQueue string, workflowFn interface{}, workflowArgs interface{}, opts ScheduleOptions) (client.ScheduleOptions, error) {
	if opts.ScheduleID == "" {
		return client.ScheduleOptions{}, fmt.Errorf("schedule: ScheduleID is required")
	}
	if opts.CronExpression == "" && opts.Interval == 0 {
		return client.ScheduleOptions{}, fmt.Errorf("schedule %q: one of CronExpression or Interval is required", opts.ScheduleID)
	}
	if opts.CronExpression != "" && opts.Interval != 0 {
		return client.ScheduleOptions{}, fmt.Errorf("schedule %q: CronExpression and Interval are mutually exclusive", opts.ScheduleID)
	}

	tq := opts.TaskQueue
	if tq == "" {
		tq = taskQueue
	}

	spec := client.ScheduleSpec{}
	if opts.CronExpression != "" {
		spec.CronExpressions = []string{opts.CronExpression}
	} else {
		spec.Intervals = []client.ScheduleIntervalSpec{{Every: opts.Interval}}
	}
	spec.StartAt = opts.StartTime
	spec.EndAt = opts.EndTime

	overlap := opts.OverlapPolicy
	if overlap == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		overlap = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}

	return client.ScheduleOptions{
		ID:   opts.ScheduleID,
		Spec: spec,
		Action: &client.ScheduleWorkflowAction{
			ID:                       opts.ScheduleID,
			Workflow:                 workflowFn,
			Args:                     []interface{}{workflowArgs},
			TaskQueue:                tq,
			WorkflowExecutionTimeout: opts.WorkflowExecutionTimeout,
		},
		Overlap:        overlap,
		CatchupWindow:  opts.CatchupWindow,
		PauseOnFailure: opts.PauseOnFailure,
	}, nil
}

// DeleteSchedule removes a schedule by ID.
func DeleteSchedule(ctx context.Context, c client.Client, scheduleID string) error {
	handle := c.ScheduleClient().GetHandle(ctx, scheduleID)
	if err := handle.Delete(ctx); err != nil {
		return fmt.Errorf("delete schedule %q: %w", scheduleID, err)
	}
	return nil
}

// Now re-exports workflow.Now so workflow code can import from one place.
func Now(ctx workflow.Context) time.Time {
	return workflow.Now(ctx)
}
