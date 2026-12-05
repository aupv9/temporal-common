package workflow

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"time"

	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/aupv9/temporal-common/activity"
)

// compensation holds a single rollback step.
type compensation struct {
	activityFn interface{}
	args       []interface{}
	stepName   string
}

// Saga manages distributed saga compensation.
//
// Usage pattern — in every workflow:
//
//	saga := temporalcommon.NewSaga(ctx,
//	    temporalcommon.WithDLQHandler(temporalcommon.NewActivityDLQHandler(MyDLQSinkActivity)),
//	)
//	defer saga.Compensate() // automatically rolls back if not completed
//
//	result, err := executeStep(ctx)
//	if err != nil { return err }
//	saga.AddCompensation(RollbackStep, result.ID)
//
//	pivotResult, err := executeIrreversibleStep(ctx)
//	if err != nil { return err } // pivot not committed → full rollback
//	saga.SetPivot() // pivot committed → from here on, recover forward
//
//	saga.Complete() // prevents Compensate from rolling back on success
type Saga struct {
	ctx           workflow.Context
	id            string
	runID         string
	compensations []compensation
	pivotIdx      int  // -1 means no pivot set
	completed     bool // set by Complete(); guards defer Compensate()
	logger        log.Logger
	dlqHandler    CompensationDLQHandler // optional; nil = log-only (existing behaviour)
	stuckAfter    time.Duration          // see WithCompensationStuckAfter
}

// NewSaga initialises a Saga bound to the given workflow context.
// Call defer saga.Compensate() immediately after.
// Pass SagaOption values to configure DLQ handling and other behaviour.
func NewSaga(ctx workflow.Context, opts ...SagaOption) *Saga {
	info := workflow.GetInfo(ctx)
	s := &Saga{
		ctx:        ctx,
		id:         info.WorkflowExecution.ID,
		runID:      info.WorkflowExecution.RunID,
		pivotIdx:   -1,
		logger:     workflow.GetLogger(ctx),
		stuckAfter: DefaultCompensationStuckAfter,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// AddCompensation registers a rollback step.
// Call this immediately after each forward step succeeds.
// activityFn must be a registered activity function.
func (s *Saga) AddCompensation(activityFn interface{}, args ...interface{}) {
	s.compensations = append(s.compensations, compensation{
		activityFn: activityFn,
		args:       args,
		stepName:   getFunctionName(activityFn),
	})
}

// SetPivot records that the saga's pivot — the irreversible step — has
// committed. Call it immediately AFTER the pivot step succeeds, never before:
// if the pivot step itself fails, the saga must still roll back fully.
//
// Once the pivot is set, the saga can no longer be undone, only completed:
//   - compensations registered BEFORE the pivot are NOT executed (rolling them
//     back after an irreversible commit would leave the system inconsistent);
//   - compensations registered AFTER the pivot still run in LIFO order;
//   - the DLQ handler (if any) receives a CompensationFailureEvent with
//     PastPivot=true so an operator can drive forward recovery.
//
// Steps after the pivot should be retriable until they succeed (e.g. unlimited
// retries); a permanent failure there needs human intervention.
func (s *Saga) SetPivot() {
	s.pivotIdx = len(s.compensations)
}

// Complete marks the saga as successfully finished.
// After Complete, defer saga.Compensate() becomes a no-op.
// Must be the last call in the workflow happy path.
func (s *Saga) Complete() {
	s.completed = true
}

// Compensate executes the registered compensations in LIFO order.
// It is a no-op if Complete() was called (success path).
//
// Compensation runs on a disconnected context, so it still executes when the
// workflow is cancelled. (Termination and workflow timeouts kill the workflow
// without running any code — do not use them to stop a saga; cancel it.)
//
// If the pivot was set, only compensations registered after it run; see
// SetPivot. Compensation activities retry with backoff and no attempt limit.
// A compensation that fails permanently (it returned a non-retryable error,
// or was cancelled) is logged as a CompensationError and reported to the DLQ
// handler; the remaining steps still execute to maximise cleanup.
//
// Operators are alerted through metrics: SagaCompensationStuckMetric when
// compensation is still running after WithCompensationStuckAfter (a step
// keeps failing), SagaCompensationFailedMetric for a step that failed
// permanently and SagaPastPivotMetric for a saga that failed after its pivot.
func (s *Saga) Compensate() {
	if s.completed {
		return
	}
	pastPivot := s.pivotIdx >= 0
	if len(s.compensations) == 0 && !pastPivot {
		return
	}

	// The workflow context may already be cancelled (that is often WHY we are
	// compensating). Activities scheduled on a cancelled context fail
	// immediately, so cleanup must run on a disconnected context.
	ctx, _ := workflow.NewDisconnectedContext(s.ctx)
	compensationCtx := workflow.WithActivityOptions(ctx, compensationActivityOptions)

	first := 0
	if pastPivot {
		first = s.pivotIdx
		s.reportPastPivot(ctx)
	}

	s.logger.Info("saga: starting compensation",
		"sagaID", s.id,
		"steps", len(s.compensations)-first,
		"pastPivot", pastPivot,
	)

	var watch *stuckWatch
	if len(s.compensations) > first {
		watch = s.watchCompensation(ctx)
	}

	// LIFO: iterate from last to first, stopping at the pivot if one is set.
	for i := len(s.compensations) - 1; i >= first; i-- {
		c := s.compensations[i]
		s.logger.Info("saga: compensating step",
			"sagaID", s.id,
			"step", c.stepName,
			"index", i,
		)

		future := workflow.ExecuteActivity(compensationCtx, c.activityFn, c.args...)
		if err := watch.wait(ctx, future, c.stepName); err != nil {
			compErr := activity.NewCompensationError(
				fmt.Sprintf("step %q failed permanently", c.stepName),
				s.id,
				c.stepName,
				err,
			)
			s.logger.Error("saga: compensation step failed — human intervention required",
				"sagaID", s.id,
				"step", c.stepName,
				"error", compErr,
			)
			sagaMetric(ctx, SagaCompensationFailedMetric, c.stepName)

			// Route to DLQ handler if configured.
			if s.dlqHandler != nil {
				event := CompensationFailureEvent{
					SagaID:       s.id,
					RunID:        s.runID,
					StepName:     c.stepName,
					StepIndex:    i,
					ErrorMessage: err.Error(),
					OccurredAt:   workflow.Now(ctx),
				}
				func() {
					defer func() {
						if r := recover(); r != nil {
							s.logger.Error("saga: DLQ handler panicked",
								"sagaID", s.id,
								"step", c.stepName,
								"panic", r,
							)
						}
					}()
					s.dlqHandler.OnCompensationFailed(ctx, event)
				}()
			}
			// Do NOT return — continue compensating remaining steps.
		}
	}

	watch.stop()
	s.logger.Info("saga: compensation complete", "sagaID", s.id)
}

// reportPastPivot logs and reports (via the DLQ handler) that the saga failed
// after its pivot, so the pre-pivot steps were intentionally not compensated
// and the saga needs forward recovery. Reported before any post-pivot
// compensation runs so operators are alerted without delay.
func (s *Saga) reportPastPivot(ctx workflow.Context) {
	skipped := make([]string, 0, s.pivotIdx)
	for i := s.pivotIdx - 1; i >= 0; i-- {
		skipped = append(skipped, s.compensations[i].stepName)
	}
	msg := fmt.Sprintf("saga failed after its pivot; %d pre-pivot step(s) not compensated — forward recovery required", len(skipped))
	if len(skipped) > 0 {
		msg += ": " + strings.Join(skipped, ", ")
	}
	s.logger.Error("saga: failed after pivot — human intervention required",
		"sagaID", s.id,
		"skippedSteps", skipped,
	)
	sagaMetric(ctx, SagaPastPivotMetric, pivotStepName)
	if s.dlqHandler == nil {
		return
	}
	event := CompensationFailureEvent{
		SagaID:       s.id,
		RunID:        s.runID,
		StepName:     pivotStepName,
		StepIndex:    s.pivotIdx,
		ErrorMessage: msg,
		OccurredAt:   workflow.Now(ctx),
		PastPivot:    true,
		SkippedSteps: skipped,
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("saga: DLQ handler panicked", "sagaID", s.id, "step", pivotStepName, "panic", r)
		}
	}()
	s.dlqHandler.OnCompensationFailed(ctx, event)
}

// pivotStepName is the StepName of the CompensationFailureEvent emitted when
// a saga fails after its pivot.
const pivotStepName = "saga-pivot"

// compensationActivityOptions gives compensation activities retries with no
// attempt limit: transient failures are retried until they succeed.
// A compensation activity that returns a non-retryable error (for example
// NewBusinessError) still fails immediately — that is how it signals a
// permanent failure, which Compensate routes to the DLQ handler.
var compensationActivityOptions = workflow.ActivityOptions{
	StartToCloseTimeout: 1 * time.Hour,
	HeartbeatTimeout:    60 * time.Second,
	RetryPolicy: &temporal.RetryPolicy{
		InitialInterval:        5 * time.Second,
		BackoffCoefficient:     2.0,
		MaximumInterval:        5 * time.Minute,
		MaximumAttempts:        0,   // unlimited
		NonRetryableErrorTypes: nil, // no extra types; errors flagged non-retryable still stop retries
	},
}

// getFunctionName extracts a human-readable name from an activity function pointer.
// Used for logging and CompensationError step labels only — not workflow state.
func getFunctionName(fn interface{}) string {
	name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
	if name == "" {
		return "unknown"
	}
	return name
}
