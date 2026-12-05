package workflow

import (
	"errors"
	"fmt"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// ActivityCall describes a single activity invocation for parallel execution.
// Fn must be a registered activity function; Args are its arguments (excluding ctx).
// ResultPtr, if non-nil, receives the deserialised activity result.
type ActivityCall struct {
	// Fn is the activity function to execute. Must be registered with the worker.
	Fn interface{}

	// Args are the arguments passed to Fn (excluding the context.Context first arg).
	Args []interface{}

	// ResultPtr is an optional pointer into which the activity result is decoded.
	// Pass nil for activities that return only error.
	ResultPtr interface{}
}

// ParallelResult holds the outcome of a single activity in a parallel batch.
type ParallelResult struct {
	// Index is the position of this activity in the original ActivityCall slice.
	Index int

	// Err is non-nil if this activity failed.
	Err error
}

// DefaultMaxParallelActivities is how many activities ExecuteParallel keeps in
// flight at once unless ParallelOptions.MaxConcurrency says otherwise. Large
// unbounded fan-outs overload downstream services and bloat workflow history;
// for thousands of items, batch them in child workflows instead.
const DefaultMaxParallelActivities = 50

// ParallelOptions tunes ExecuteParallelWithOptions.
type ParallelOptions struct {
	// MaxConcurrency caps how many activities run at the same time.
	// 0 means DefaultMaxParallelActivities; a negative value means no limit.
	MaxConcurrency int

	// FailFast stops starting new activities after the first failure and
	// cancels the ones still running. Activities that never started are
	// reported with ErrParallelSkipped.
	//
	// With the library's activity presets, a cancelled activity's real
	// outcome is awaited: one that completes anyway is reported with a nil
	// Err, so the caller can still compensate it.
	FailFast bool
}

// ErrParallelSkipped is the ParallelResult.Err of an activity that was never
// started because FailFast stopped the batch.
var ErrParallelSkipped = errors.New("not started: an earlier activity failed (FailFast)")

// ExecuteParallel runs the activities concurrently (fan-out), at most
// DefaultMaxParallelActivities at a time, and waits until all complete
// (fan-in). Each activity is scheduled as an independent Temporal task.
//
// Results are collected in the order activities complete, not input order.
// Use ParallelResult.Index to correlate results with the input slice.
//
// If any activity fails, ExecuteParallel still waits for the remaining ones
// and returns all errors combined. Callers can inspect individual errors via
// the returned []ParallelResult. Use ExecuteParallelWithOptions to change the
// concurrency limit or to stop at the first failure.
//
// Example:
//
//	results, err := workflow.ExecuteParallel(ctx, []workflow.ActivityCall{
//	    {Fn: ValidateInputActivity,   Args: []interface{}{input},      ResultPtr: &validation},
//	    {Fn: CheckQuotaActivity,      Args: []interface{}{quotaInput}, ResultPtr: &quota},
//	    {Fn: CheckPermissionActivity, Args: []interface{}{permInput}},
//	})
//	if err != nil {
//	    return err // at least one activity failed
//	}
func ExecuteParallel(ctx workflow.Context, calls []ActivityCall) ([]ParallelResult, error) {
	return ExecuteParallelWithOptions(ctx, calls, ParallelOptions{})
}

// ExecuteParallelWithOptions is ExecuteParallel with a configurable
// concurrency limit and optional fail-fast behaviour.
func ExecuteParallelWithOptions(ctx workflow.Context, calls []ActivityCall, opts ParallelOptions) ([]ParallelResult, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	limit := opts.MaxConcurrency
	if limit == 0 {
		limit = DefaultMaxParallelActivities
	}
	if limit < 0 || limit > len(calls) {
		limit = len(calls)
	}

	runCtx, cancel := workflow.WithCancel(ctx)
	defer cancel()

	sel := workflow.NewSelector(ctx)
	results := make([]ParallelResult, 0, len(calls))
	next, inFlight := 0, 0
	stopped := false // FailFast triggered

	start := func() {
		idx := next
		next++
		inFlight++
		call := calls[idx]
		future := workflow.ExecuteActivity(runCtx, call.Fn, call.Args...)
		sel.AddFuture(future, func(f workflow.Future) {
			inFlight--
			err := f.Get(ctx, call.ResultPtr)
			results = append(results, ParallelResult{Index: idx, Err: err})
			if err != nil && opts.FailFast && !stopped {
				stopped = true
				cancel()
			}
		})
	}

	// Sliding window: keep up to limit activities in flight.
	for next < len(calls) && inFlight < limit {
		start()
	}
	for inFlight > 0 {
		sel.Select(ctx)
		for !stopped && next < len(calls) && inFlight < limit {
			start()
		}
	}
	for ; next < len(calls); next++ {
		results = append(results, ParallelResult{Index: next, Err: ErrParallelSkipped})
	}

	// Aggregate errors. With FailFast, leave out the cancellations and skips
	// FailFast itself caused — they only hide the failure that matters.
	var errs []error
	for _, r := range results {
		if r.Err == nil {
			continue
		}
		if stopped && (errors.Is(r.Err, ErrParallelSkipped) || temporal.IsCanceledError(r.Err)) {
			continue
		}
		errs = append(errs, fmt.Errorf("activity[%d]: %w", r.Index, r.Err))
	}
	if len(errs) > 0 {
		return results, combineErrors(errs)
	}
	return results, nil
}

// ExecuteParallelBestEffort is like ExecuteParallel but never returns an error.
// Failed activities are recorded in ParallelResult.Err — the caller decides
// which failures are acceptable. Useful for non-critical parallel enrichments
// (notifications, analytics events) that should never block the main saga.
func ExecuteParallelBestEffort(ctx workflow.Context, calls []ActivityCall) []ParallelResult {
	results, _ := ExecuteParallel(ctx, calls)
	return results
}

// combineErrors joins multiple errors into a single descriptive error.
func combineErrors(errs []error) error {
	if len(errs) == 1 {
		return errs[0]
	}
	msg := fmt.Sprintf("%d activities failed:", len(errs))
	for _, e := range errs {
		msg += "\n  - " + e.Error()
	}
	return fmt.Errorf("%s", msg)
}
