package client

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

const testWorkflowID = "process-request-req-1"

func testWorkflow(_ context.Context, _ string) error { return nil }

func alreadyStartedErr(runID string) error {
	return serviceerror.NewWorkflowExecutionAlreadyStarted("workflow execution already started", "req-id", runID)
}

func describeResp(runID string, status enumspb.WorkflowExecutionStatus) *workflowservice.DescribeWorkflowExecutionResponse {
	return &workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
			Execution: &commonpb.WorkflowExecution{WorkflowId: testWorkflowID, RunId: runID},
			Status:    status,
		},
	}
}

// startOpts captures the StartWorkflowOptions passed to ExecuteWorkflow.
func expectExecute(c *mocks.Client, captured *sdkclient.StartWorkflowOptions, run sdkclient.WorkflowRun, err error) {
	c.On("ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, "arg").
		Run(func(args mock.Arguments) {
			*captured = args.Get(1).(sdkclient.StartWorkflowOptions)
		}).
		Return(run, err).Once()
}

func TestStartOrAttach_FreshStart(t *testing.T) {
	c := mocks.NewClient(t)
	run := mocks.NewWorkflowRun(t)
	run.On("GetID").Return(testWorkflowID)
	run.On("GetRunID").Return("run-new")
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, run, nil)

	h, err := StartOrAttach(context.Background(), c, testWorkflowID, "tq", testWorkflow, "arg")

	require.NoError(t, err)
	assert.Equal(t, WorkflowHandle{WorkflowID: testWorkflowID, RunID: "run-new"}, h)
	assert.Equal(t, testWorkflowID, opts.ID)
	assert.Equal(t, "tq", opts.TaskQueue)
	assert.Equal(t, enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, opts.WorkflowIDReusePolicy,
		"default must never re-run a finished execution")
	assert.True(t, opts.WorkflowExecutionErrorWhenAlreadyStarted,
		"without this the SDK hides an existing run behind a nil error")
}

func TestStartOrAttach_AlreadyRunning(t *testing.T) {
	c := mocks.NewClient(t)
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, nil, alreadyStartedErr("run-1"))
	c.On("DescribeWorkflowExecution", mock.Anything, testWorkflowID, "").
		Return(describeResp("run-1", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING), nil).Once()

	h, err := StartOrAttach(context.Background(), c, testWorkflowID, "tq", testWorkflow, "arg")

	require.NoError(t, err)
	assert.Equal(t, WorkflowHandle{WorkflowID: testWorkflowID, RunID: "run-1", AlreadyRunning: true}, h)
}

func TestStartOrAttach_AlreadyClosed_IsNotRestarted(t *testing.T) {
	for _, status := range []enumspb.WorkflowExecutionStatus{
		enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
		enumspb.WORKFLOW_EXECUTION_STATUS_FAILED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
	} {
		t.Run(status.String(), func(t *testing.T) {
			c := mocks.NewClient(t)
			var opts sdkclient.StartWorkflowOptions
			// .Once(): a second ExecuteWorkflow call (a re-run) fails the mock.
			expectExecute(c, &opts, nil, alreadyStartedErr("run-old"))
			c.On("DescribeWorkflowExecution", mock.Anything, testWorkflowID, "").
				Return(describeResp("run-old", status), nil).Once()

			h, err := StartOrAttach(context.Background(), c, testWorkflowID, "tq", testWorkflow, "arg")

			require.NoError(t, err)
			assert.Equal(t, WorkflowHandle{WorkflowID: testWorkflowID, RunID: "run-old", AlreadyClosed: true}, h)
			c.AssertNumberOfCalls(t, "ExecuteWorkflow", 1)
		})
	}
}

func TestStartOrAttachWithOptions_KeepsExplicitReusePolicy(t *testing.T) {
	c := mocks.NewClient(t)
	run := mocks.NewWorkflowRun(t)
	run.On("GetID").Return(testWorkflowID)
	run.On("GetRunID").Return("run-retry")
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, run, nil)

	_, err := StartOrAttachWithOptions(context.Background(), c, testWorkflowID, sdkclient.StartWorkflowOptions{
		ID:                    "ignored",
		TaskQueue:             "tq",
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, testWorkflow, "arg")

	require.NoError(t, err)
	assert.Equal(t, testWorkflowID, opts.ID, "workflowID argument wins over opts.ID")
	assert.Equal(t, enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, opts.WorkflowIDReusePolicy)
	assert.True(t, opts.WorkflowExecutionErrorWhenAlreadyStarted)
}

func TestStartOrAttach_DescribeFails(t *testing.T) {
	c := mocks.NewClient(t)
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, nil, alreadyStartedErr("run-1"))
	c.On("DescribeWorkflowExecution", mock.Anything, testWorkflowID, "").
		Return(nil, errors.New("frontend unavailable")).Once()

	_, err := StartOrAttach(context.Background(), c, testWorkflowID, "tq", testWorkflow, "arg")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "frontend unavailable")
}

func TestStartOrAttach_OtherStartErrorIsReturned(t *testing.T) {
	c := mocks.NewClient(t)
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, nil, errors.New("namespace not found"))

	_, err := StartOrAttach(context.Background(), c, testWorkflowID, "tq", testWorkflow, "arg")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "namespace not found")
}

func TestStartOrAttach_EmptyWorkflowID(t *testing.T) {
	c := mocks.NewClient(t) // no expectations: nothing may be called

	_, err := StartOrAttach(context.Background(), c, "", "tq", testWorkflow, "arg")

	require.Error(t, err)
}
