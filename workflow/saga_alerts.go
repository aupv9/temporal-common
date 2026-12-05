package workflow

import (
	"time"

	"go.temporal.io/sdk/workflow"
)

// Metrics emitted by Saga.Compensate through the workflow metrics handler
// (replay-safe: nothing is counted twice when a workflow is replayed). Each
// carries the SDK's workflow tags (namespace, task_queue, workflow_type) and
// a "step" label with the compensation step's name. All three mean an
// operator should look at the saga.
const (
	// SagaCompensationStuckMetric counts sagas whose compensation is still
	// running CompensationStuckAfter after it started, usually because a
	// compensation step keeps failing and is being retried. "step" is the step
	// it is blocked on. Reported once per saga.
	SagaCompensationStuckMetric = "temporal_common_saga_compensation_stuck_total"

	// SagaCompensationFailedMetric counts compensation steps that failed
	// permanently (non-retryable error or cancelled) and were reported to the
	// DLQ handler. The step's side effect was not rolled back.
	SagaCompensationFailedMetric = "temporal_common_saga_compensation_failed_total"

	// SagaPastPivotMetric counts sagas that failed after their pivot and need
	// forward recovery. "step" is "saga-pivot".
	SagaPastPivotMetric = "temporal_common_saga_past_pivot_total"
)

// DefaultCompensationStuckAfter is how long a saga's compensation may run
// before it is reported as stuck, unless WithCompensationStuckAfter says
// otherwise. Compensation steps retry without limit (backoff up to 5 minutes),
// so a step failing for this long is not going to recover by itself soon.
const DefaultCompensationStuckAfter = 15 * time.Minute

// CompensationStuckChangeID is the workflow.GetVersion change ID behind the
// stuck-compensation timer: an execution that started compensating before
// this change keeps compensating without the timer, so it replays unchanged.
const CompensationStuckChangeID = "temporal-common-saga-compensation-stuck-timer-2026-12"

// WithCompensationStuckAfter sets how long compensation may run before the
// saga is reported as stuck (SagaCompensationStuckMetric and an error log).
// The report does not stop compensation: the step keeps retrying. A value
// <= 0 disables the check. Default: DefaultCompensationStuckAfter.
func WithCompensationStuckAfter(d time.Duration) SagaOption {
	return func(s *Saga) {
		s.stuckAfter = d
	}
}

// stuckWatch reports, once, a compensation still running after stuckAfter.
// It is a single durable timer for the whole compensation.
type stuckWatch struct {
	saga   *Saga
	timer  workflow.Future
	cancel workflow.CancelFunc
	done   bool // the timer fired or was stopped
}

// watchCompensation starts the stuck timer on ctx (the saga's disconnected
// context), or returns nil when the check is disabled or the execution
// started compensating before the timer existed.
func (s *Saga) watchCompensation(ctx workflow.Context) *stuckWatch {
	if s.stuckAfter <= 0 {
		return nil
	}
	if workflow.GetVersion(ctx, CompensationStuckChangeID, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		return nil
	}
	timerCtx, cancel := workflow.WithCancel(ctx)
	return &stuckWatch{saga: s, timer: workflow.NewTimer(timerCtx, s.stuckAfter), cancel: cancel}
}

// wait blocks until the compensation step's future is ready and returns its
// error. If the stuck timer fires first, the saga is reported as stuck on
// step, then wait keeps waiting for the step.
func (w *stuckWatch) wait(ctx workflow.Context, step workflow.Future, stepName string) error {
	if w != nil && !w.done {
		sel := workflow.NewSelector(ctx)
		sel.AddFuture(step, func(workflow.Future) {})
		sel.AddFuture(w.timer, func(t workflow.Future) {
			w.done = true
			if t.Get(ctx, nil) == nil {
				w.saga.reportStuck(ctx, stepName)
			}
		})
		sel.Select(ctx)
	}
	return step.Get(ctx, nil)
}

// stop cancels the timer if compensation finished before it fired.
func (w *stuckWatch) stop() {
	if w != nil && !w.done {
		w.done = true
		w.cancel()
	}
}

func (s *Saga) reportStuck(ctx workflow.Context, stepName string) {
	sagaMetric(ctx, SagaCompensationStuckMetric, stepName)
	s.logger.Error("saga: compensation still running — a step keeps failing, check it",
		"sagaID", s.id,
		"step", stepName,
		"runningFor", s.stuckAfter.String(),
	)
}

func sagaMetric(ctx workflow.Context, name, stepName string) {
	workflow.GetMetricsHandler(ctx).
		WithTags(map[string]string{"step": stepName}).
		Counter(name).Inc(1)
}
