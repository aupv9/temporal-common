package workflow

import (
	"time"

	"go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/activity"
)

// SLABreachMetric is the counter WatchSLA increments (labels: level plus the
// SDK's workflow tags such as workflow_type and task_queue). Alert on it.
const SLABreachMetric = "temporal_common_sla_breach_total"

// SLA breach levels.
const (
	SLALevelWarn   = "warn"
	SLALevelBreach = "breach"
)

// SLAPolicy configures WatchSLA. At least one of WarnAfter / BreachAfter must
// be positive.
type SLAPolicy struct {
	// WarnAfter is the elapsed time after which a "warn" is raised.
	WarnAfter time.Duration

	// BreachAfter is the elapsed time after which a "breach" is raised.
	BreachAfter time.Duration

	// Since is the reference start time. Zero means this run's start time.
	// Pass the original start time when the workflow continues as new, so the
	// SLA keeps counting across runs.
	Since time.Time

	// OnBreachActivity, if set, is a registered activity called once per level
	// with an SLABreach argument (e.g. to page on-call or open a ticket).
	OnBreachActivity interface{}

	// OnBreachOptions sets the activity options for OnBreachActivity.
	// nil means activity.WithNotificationOptions (best effort).
	OnBreachOptions func(workflow.Context) workflow.Context
}

// SLABreach describes a warn/breach raised by WatchSLA.
type SLABreach struct {
	WorkflowID   string
	RunID        string
	WorkflowType string
	Level        string        // SLALevelWarn or SLALevelBreach
	Threshold    time.Duration // the WarnAfter / BreachAfter that was crossed
	Elapsed      time.Duration // time since Since when it was raised
	At           time.Time     // workflow time when it was raised
}

// WatchSLA starts a watcher inside the workflow that raises "warn" and
// "breach" once each when the workflow runs longer than the policy allows.
// Each level increments SLABreachMetric, is logged, and calls
// OnBreachActivity if set.
//
// Because it runs in the workflow itself (durable timers), every workflow is
// alerted exactly once per level — no matter how many workers run — and the
// watcher survives worker restarts. Call it near the top of the workflow;
// call the returned stop function once the SLA no longer applies (e.g. the
// work is done and only cleanup remains). It also stops when the workflow ends.
func WatchSLA(ctx workflow.Context, policy SLAPolicy) (stop func()) {
	watchCtx, cancel := workflow.WithCancel(ctx)
	info := workflow.GetInfo(ctx)
	since := policy.Since
	if since.IsZero() {
		since = info.WorkflowStartTime
	}

	levels := []struct {
		name  string
		after time.Duration
	}{
		{SLALevelWarn, policy.WarnAfter},
		{SLALevelBreach, policy.BreachAfter},
	}

	workflow.Go(watchCtx, func(ctx workflow.Context) {
		for _, lvl := range levels {
			if lvl.after <= 0 {
				continue
			}
			if wait := since.Add(lvl.after).Sub(workflow.Now(ctx)); wait > 0 {
				if err := workflow.Sleep(ctx, wait); err != nil {
					return // stopped or workflow cancelled
				}
			}
			now := workflow.Now(ctx)
			breach := SLABreach{
				WorkflowID:   info.WorkflowExecution.ID,
				RunID:        info.WorkflowExecution.RunID,
				WorkflowType: info.WorkflowType.Name,
				Level:        lvl.name,
				Threshold:    lvl.after,
				Elapsed:      now.Sub(since),
				At:           now,
			}
			raiseSLA(ctx, policy, breach)
		}
	})
	return cancel
}

func raiseSLA(ctx workflow.Context, policy SLAPolicy, b SLABreach) {
	// The workflow metrics handler is replay-aware: no double counting on replay.
	workflow.GetMetricsHandler(ctx).
		WithTags(map[string]string{"level": b.Level}).
		Counter(SLABreachMetric).Inc(1)

	logger := workflow.GetLogger(ctx)
	if b.Level == SLALevelBreach {
		logger.Error("sla: breach", "threshold", b.Threshold.String(), "elapsed", b.Elapsed.String())
	} else {
		logger.Warn("sla: warn", "threshold", b.Threshold.String(), "elapsed", b.Elapsed.String())
	}

	if policy.OnBreachActivity == nil {
		return
	}
	withOpts := policy.OnBreachOptions
	if withOpts == nil {
		withOpts = activity.WithNotificationOptions
	}
	if err := workflow.ExecuteActivity(withOpts(ctx), policy.OnBreachActivity, b).Get(ctx, nil); err != nil {
		logger.Error("sla: breach activity failed", "level", b.Level, "error", err)
	}
}
