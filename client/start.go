package client

import (
	"context"
	"errors"
	"fmt"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// WorkflowHandle is a lightweight reference to a workflow execution returned by
// StartOrAttach. At most one of AlreadyRunning / AlreadyClosed is true; both
// false means this call started a new execution.
type WorkflowHandle struct {
	// WorkflowID is the business-level workflow identifier.
	WorkflowID string

	// RunID is the run this handle refers to: the new run, or the existing one.
	RunID string

	// AlreadyRunning is true when an execution with this WorkflowID was already
	// running; no new execution was started.
	AlreadyRunning bool

	// AlreadyClosed is true when an execution with this WorkflowID had already
	// finished (completed, failed, cancelled, terminated or timed out) and the
	// reuse policy did not allow a new run. Nothing was started. Fetch the
	// earlier outcome with client.GetWorkflow(ctx, WorkflowID, RunID).Get(ctx, &result).
	AlreadyClosed bool
}

// StartOrAttach starts a workflow with the given workflowID exactly once.
// One workflowID maps to one business execution: repeated calls never start
// the process again, whether the first execution is still running or finished.
//
// Semantics (default reuse policy REJECT_DUPLICATE):
//   - No execution with this ID yet: starts one; both flags false.
//   - An execution is running: returns its handle with AlreadyRunning=true.
//   - An execution already finished: returns its handle with AlreadyClosed=true.
//     It is NOT re-run, even if it failed; use a new workflowID (or
//     StartOrAttachWithOptions with ALLOW_DUPLICATE_FAILED_ONLY) to retry.
//
// This makes starts safe under API retries and at-least-once delivery.
// Use workflowID = "<workflow-type>-<entity-id>" for natural deduplication,
// e.g. "process-request-req-123".
func StartOrAttach(
	ctx context.Context,
	c client.Client,
	workflowID string,
	taskQueue string,
	workflowFn interface{},
	args ...interface{},
) (WorkflowHandle, error) {
	return StartOrAttachWithOptions(ctx, c, workflowID, client.StartWorkflowOptions{
		TaskQueue: taskQueue,
	}, workflowFn, args...)
}

// StartOrAttachWithOptions is like StartOrAttach but accepts full StartWorkflowOptions.
//   - opts.ID is overridden by the workflowID argument.
//   - opts.WorkflowIDReusePolicy defaults to REJECT_DUPLICATE when left
//     unspecified; an explicit choice (e.g. ALLOW_DUPLICATE_FAILED_ONLY) is kept.
//   - opts.WorkflowExecutionErrorWhenAlreadyStarted is always forced to true;
//     without it the SDK silently returns the existing run and an existing
//     execution would be reported as newly started.
func StartOrAttachWithOptions(
	ctx context.Context,
	c client.Client,
	workflowID string,
	opts client.StartWorkflowOptions,
	workflowFn interface{},
	args ...interface{},
) (WorkflowHandle, error) {
	if workflowID == "" {
		return WorkflowHandle{}, fmt.Errorf("StartOrAttach: workflowID is required")
	}

	opts.ID = workflowID
	if opts.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_UNSPECIFIED {
		opts.WorkflowIDReusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	}
	opts.WorkflowExecutionErrorWhenAlreadyStarted = true

	we, err := c.ExecuteWorkflow(ctx, opts, workflowFn, args...)
	if err == nil {
		return WorkflowHandle{
			WorkflowID: we.GetID(),
			RunID:      we.GetRunID(),
		}, nil
	}

	// The server returns WorkflowExecutionAlreadyStarted both when a run is in
	// progress and when a closed run blocks reuse under the reuse policy.
	var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
	if !errors.As(err, &alreadyStarted) {
		return WorkflowHandle{}, fmt.Errorf("start workflow %q: %w", workflowID, err)
	}

	resp, descErr := c.DescribeWorkflowExecution(ctx, workflowID, "")
	if descErr != nil {
		return WorkflowHandle{}, fmt.Errorf(
			"workflow %q already started but describe failed: %w", workflowID, descErr)
	}
	info := resp.GetWorkflowExecutionInfo()
	if info == nil {
		return WorkflowHandle{}, fmt.Errorf(
			"workflow %q already started but describe returned no execution info", workflowID)
	}

	running := info.GetStatus() == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
	return WorkflowHandle{
		WorkflowID:     workflowID,
		RunID:          info.GetExecution().GetRunId(),
		AlreadyRunning: running,
		AlreadyClosed:  !running,
	}, nil
}
