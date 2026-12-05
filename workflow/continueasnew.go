package workflow

import (
	"go.temporal.io/sdk/workflow"
)

// DefaultMaxHistoryLength is the history length at which ShouldContinueAsNew
// returns true when ContinueAsNewOptions.MaxHistoryLength is 0. Temporal
// terminates a workflow at 51,200 events or 50 MB of history, and replay cost
// grows with history, so long-running workflows should roll over well before.
const DefaultMaxHistoryLength = 10_000

// ContinueAsNewOptions configures ShouldContinueAsNew.
type ContinueAsNewOptions struct {
	// MaxHistoryLength triggers continue-as-new once the history has at least
	// this many events. 0 means DefaultMaxHistoryLength.
	MaxHistoryLength int
}

// ShouldContinueAsNew reports whether the workflow should continue as new now:
// the server suggests it (history close to its size/length limits) or the
// history has reached opts.MaxHistoryLength events.
//
// Typical loop for a long-running workflow:
//
//	for {
//	    if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{}) {
//	        state.Pending = append(state.Pending, temporalcommon.DrainSignals[Item](ctx, "items")...)
//	        return temporalcommon.ContinueAsNew(ctx, MyWorkflow, state)
//	    }
//	    // ... process the next batch ...
//	}
//
// Do not continue as new while a saga has uncompleted steps: compensations
// registered in this run do not carry over to the next one.
func ShouldContinueAsNew(ctx workflow.Context, opts ContinueAsNewOptions) bool {
	return shouldContinueAsNew(workflow.GetInfo(ctx), opts)
}

// historyInfo is the part of *workflow.Info that ShouldContinueAsNew reads.
type historyInfo interface {
	GetContinueAsNewSuggested() bool
	GetCurrentHistoryLength() int
}

func shouldContinueAsNew(info historyInfo, opts ContinueAsNewOptions) bool {
	if info.GetContinueAsNewSuggested() {
		return true
	}
	limit := opts.MaxHistoryLength
	if limit <= 0 {
		limit = DefaultMaxHistoryLength
	}
	return info.GetCurrentHistoryLength() >= limit
}

// ContinueAsNew waits until every signal and update handler has finished, then
// returns the error that makes the workflow continue as new with args. Return
// it from the workflow function. Waiting for handlers avoids dropping work an
// in-flight handler is still doing (and losing its update result).
//
// Signals still buffered and unread are NOT carried over — drain them with
// DrainSignals and pass them in args.
func ContinueAsNew(ctx workflow.Context, workflowFn interface{}, args ...interface{}) error {
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return err
	}
	return workflow.NewContinueAsNewError(ctx, workflowFn, args...)
}

// DrainSignals receives, without blocking, every signal already buffered on
// the named channel and returns them in arrival order. Use it right before
// ContinueAsNew so pending signals can be passed to the next run.
func DrainSignals[T any](ctx workflow.Context, signalName string) []T {
	ch := workflow.GetSignalChannel(ctx, signalName)
	var out []T
	for {
		var v T
		if !ch.ReceiveAsync(&v) {
			return out
		}
		out = append(out, v)
	}
}
