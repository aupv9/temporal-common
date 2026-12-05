//go:build integration

package integration_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

const approvalGateID = "change-request-1"

func approvalWorkflow(ctx workflow.Context) (temporalcommon.ApprovalResult, error) {
	return temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
		ApprovalID: approvalGateID,
		Timeout:    time.Hour,
		Approvers:  []string{"alice"},
	})
}

// submitWhenGateOpen retries until the gate is waiting (before that every
// decision is rejected with "no gate ... is waiting") and returns the first
// other outcome.
func submitWhenGateOpen(ctx context.Context, t *testing.T, c client.Client, id string, d temporalcommon.ApprovalResult) (temporalcommon.ApprovalResult, error) {
	t.Helper()
	for {
		res, err := temporalcommon.SubmitApproval(ctx, c, id, d)
		if err == nil || !strings.Contains(err.Error(), "is waiting") {
			return res, err
		}
		select {
		case <-ctx.Done():
			t.Fatalf("approval gate never opened: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestApproval_UpdateValidatorRejectsBeforeHistory(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(approvalWorkflow)
	})
	c := engine.Client()

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, approvalWorkflow)
	require.NoError(t, err)

	// A non-approver is rejected by the validator.
	_, err = submitWhenGateOpen(ctx, t, c, run.GetID(), temporalcommon.ApprovalResult{
		ApprovalID: approvalGateID, Approved: true, ApproverID: "mallory",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not an allowed approver")

	// A decision for another gate is rejected.
	_, err = temporalcommon.SubmitApproval(ctx, c, run.GetID(), temporalcommon.ApprovalResult{
		ApprovalID: "some-other-gate", Approved: true, ApproverID: "alice",
	})
	require.Error(t, err)

	// The allowed approver's decision is accepted and returned.
	got, err := temporalcommon.SubmitApproval(ctx, c, run.GetID(), temporalcommon.ApprovalResult{
		ApprovalID: approvalGateID, Approved: true, ApproverID: "alice", Comment: "ok",
	})
	require.NoError(t, err)
	assert.True(t, got.Approved)
	assert.Equal(t, "alice", got.ApproverID)
	assert.False(t, got.ApprovedAt.IsZero(), "ApprovedAt is set from workflow time")

	var result temporalcommon.ApprovalResult
	require.NoError(t, run.Get(ctx, &result))
	assert.True(t, result.Approved)
	assert.Equal(t, "alice", result.ApproverID)
	assert.Equal(t, "ok", result.Comment)

	// Rejected updates never reach the history; only the accepted one does.
	accepted := 0
	for _, et := range eventTypes(ctx, t, run.GetID(), run.GetRunID()) {
		if et == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED {
			accepted++
		}
	}
	assert.Equal(t, 1, accepted)
}
