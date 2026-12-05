package workflow_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tctest "github.com/yourorg/temporal-common/testing"
	"github.com/yourorg/temporal-common/workflow"
	goworkflow "go.temporal.io/sdk/workflow"
)

// ---------------------------------------------------------------------------
// Test workflow that calls WaitForApproval
// ---------------------------------------------------------------------------

type approvalWorkflowResult struct {
	Approved   bool
	ApproverID string
	Comment    string
	TimedOut   bool
}

func approvalWorkflow(ctx goworkflow.Context, req workflow.ApprovalRequest) (approvalWorkflowResult, error) {
	result, err := workflow.WaitForApproval(ctx, req)
	if err != nil {
		return approvalWorkflowResult{}, err
	}
	return approvalWorkflowResult{
		Approved:   result.Approved,
		ApproverID: result.ApproverID,
		Comment:    result.Comment,
		TimedOut:   result.TimedOut,
	}, nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestWaitForApproval_Approved(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	req := workflow.ApprovalRequest{
		ApprovalID:  "req-123",
		Description: "Approve high-impact request",
		Timeout:     48 * time.Hour,
	}

	// Send approval signal after 1 hour of workflow time.
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow(workflow.ApprovalSignalName, workflow.ApprovalResult{
			Approved:   true,
			ApproverID: "approver@example.com",
			Comment:    "looks good",
		})
	}, time.Hour)

	env.ExecuteWorkflow(approvalWorkflow, req)

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.True(t, result.Approved)
	assert.Equal(t, "approver@example.com", result.ApproverID)
	assert.Equal(t, "looks good", result.Comment)
	assert.False(t, result.TimedOut)
}

func TestWaitForApproval_Rejected(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	req := workflow.ApprovalRequest{
		ApprovalID: "req-456",
		Timeout:    48 * time.Hour,
	}

	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow(workflow.ApprovalSignalName, workflow.ApprovalResult{
			Approved:   false,
			ApproverID: "approver@example.com",
			Comment:    "risk too high",
		})
	}, 2*time.Hour)

	env.ExecuteWorkflow(approvalWorkflow, req)

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.False(t, result.Approved)
	assert.Equal(t, "risk too high", result.Comment)
	assert.False(t, result.TimedOut)
}

func TestWaitForApproval_Timeout(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	// Timeout set to 1 hour; no signal sent → timeout fires.
	req := workflow.ApprovalRequest{
		ApprovalID: "req-789",
		Timeout:    time.Hour,
	}

	// No RegisterDelayedCallback — timeout must fire naturally.
	env.ExecuteWorkflow(approvalWorkflow, req)

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result), "timeout is not an error — workflow completes normally")
	assert.False(t, result.Approved)
	assert.True(t, result.TimedOut)
}

func TestWaitForApproval_MissingApprovalID_ReturnsError(t *testing.T) {
	badReqWorkflow := func(ctx goworkflow.Context) error {
		_, err := workflow.WaitForApproval(ctx, workflow.ApprovalRequest{
			ApprovalID: "", // missing
			Timeout:    time.Hour,
		})
		return err
	}

	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.ExecuteWorkflow(badReqWorkflow)
	env.AssertWorkflowFailed(t, "ApprovalID is required")
}

func TestWaitForApproval_ZeroTimeout_ReturnsError(t *testing.T) {
	badTimeoutWorkflow := func(ctx goworkflow.Context) error {
		_, err := workflow.WaitForApproval(ctx, workflow.ApprovalRequest{
			ApprovalID: "req-000",
			Timeout:    0, // invalid
		})
		return err
	}

	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.ExecuteWorkflow(badTimeoutWorkflow)
	env.AssertWorkflowFailed(t, "Timeout must be positive")
}

func TestWaitForApproval_SignalBeforeTimeout(t *testing.T) {
	// Signal arrives well before the timeout — timer must be cancelled implicitly.
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	req := workflow.ApprovalRequest{
		ApprovalID: "req-early",
		Timeout:    24 * time.Hour,
	}

	// Signal at 1 minute — far before 24h timeout.
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow(workflow.ApprovalSignalName, workflow.ApprovalResult{
			Approved:   true,
			ApproverID: "quick-approver",
		})
	}, time.Minute)

	env.ExecuteWorkflow(approvalWorkflow, req)

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.True(t, result.Approved)
	assert.False(t, result.TimedOut)
}

// ---------------------------------------------------------------------------
// Approval matching, authorisation, escalation, Update, multiple gates
// ---------------------------------------------------------------------------

type approvalUpdateCallbacks struct {
	accepted    bool
	rejectErr   error
	completeErr error
	result      interface{}
}

func (u *approvalUpdateCallbacks) Accept()          { u.accepted = true }
func (u *approvalUpdateCallbacks) Reject(err error) { u.rejectErr = err }
func (u *approvalUpdateCallbacks) Complete(r interface{}, err error) {
	u.result, u.completeErr = r, err
}

func approvalSignalAt(env *tctest.TestEnvironment, d time.Duration, decision workflow.ApprovalResult) {
	env.RegisterDelayedCallback(func() {
		env.Env().SignalWorkflow(workflow.ApprovalSignalName, decision)
	}, d)
}

func TestWaitForApproval_IgnoresDecisionForOtherGate(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	approvalSignalAt(env, time.Hour, workflow.ApprovalResult{ApprovalID: "other-request", Approved: true, ApproverID: "x"})
	approvalSignalAt(env, 2*time.Hour, workflow.ApprovalResult{ApprovalID: "req-1", Approved: false, ApproverID: "y"})

	env.ExecuteWorkflow(approvalWorkflow, workflow.ApprovalRequest{ApprovalID: "req-1", Timeout: 48 * time.Hour})

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.False(t, result.Approved, "the decision for another gate must not approve this one")
	assert.Equal(t, "y", result.ApproverID)
}

func TestWaitForApproval_UnauthorizedApproverIgnored(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	approvalSignalAt(env, time.Hour, workflow.ApprovalResult{ApprovalID: "req-1", Approved: true, ApproverID: "mallory"})

	env.ExecuteWorkflow(approvalWorkflow, workflow.ApprovalRequest{
		ApprovalID: "req-1", Timeout: 4 * time.Hour, Approvers: []string{"alice"},
	})

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.True(t, result.TimedOut, "an approval from someone not in Approvers must be ignored")
	assert.False(t, result.Approved)
}

var approvalEscalations int

func approvalEscalationWorkflow(ctx goworkflow.Context) (workflow.ApprovalResult, error) {
	return workflow.WaitForApproval(ctx, workflow.ApprovalRequest{
		ApprovalID:    "req-1",
		Timeout:       4 * time.Hour,
		EscalateAfter: time.Hour,
		OnEscalate:    func(goworkflow.Context, workflow.ApprovalRequest) { approvalEscalations++ },
	})
}

func TestWaitForApproval_EscalatesOnceThenKeepsWaiting(t *testing.T) {
	approvalEscalations = 0
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	approvalSignalAt(env, 2*time.Hour, workflow.ApprovalResult{ApprovalID: "req-1", Approved: true, ApproverID: "alice"})

	env.ExecuteWorkflow(approvalEscalationWorkflow)

	var result workflow.ApprovalResult
	require.NoError(t, env.GetResult(&result))
	assert.Equal(t, 1, approvalEscalations, "escalation must fire exactly once")
	assert.True(t, result.Approved, "the gate must keep waiting after escalating")
}

func TestWaitForApproval_NoEscalationWhenDecidedEarly(t *testing.T) {
	approvalEscalations = 0
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	approvalSignalAt(env, 30*time.Minute, workflow.ApprovalResult{ApprovalID: "req-1", Approved: true, ApproverID: "alice"})

	env.ExecuteWorkflow(approvalEscalationWorkflow)

	var result workflow.ApprovalResult
	require.NoError(t, env.GetResult(&result))
	assert.Equal(t, 0, approvalEscalations)
	assert.True(t, result.Approved)
}

func TestWaitForApproval_UpdateAccepted(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	cb := &approvalUpdateCallbacks{}
	env.RegisterDelayedCallback(func() {
		env.Env().UpdateWorkflow(workflow.ApprovalUpdateName, "u-1", cb,
			workflow.ApprovalResult{ApprovalID: "req-1", Approved: true, ApproverID: "alice"})
	}, time.Hour)

	env.ExecuteWorkflow(approvalWorkflow, workflow.ApprovalRequest{ApprovalID: "req-1", Timeout: 48 * time.Hour})

	var result approvalWorkflowResult
	require.NoError(t, env.GetResult(&result))
	assert.True(t, cb.accepted)
	require.NoError(t, cb.completeErr)
	assert.True(t, result.Approved)
	assert.Equal(t, "alice", result.ApproverID)
}

func TestWaitForApproval_UpdateRejectedSynchronously(t *testing.T) {
	cases := map[string]workflow.ApprovalResult{
		"wrong gate":           {ApprovalID: "other", Approved: true, ApproverID: "alice"},
		"approver not allowed": {ApprovalID: "req-1", Approved: true, ApproverID: "mallory"},
	}
	for name, decision := range cases {
		t.Run(name, func(t *testing.T) {
			env := tctest.NewTestEnvironment(t)
			defer env.Cleanup()

			cb := &approvalUpdateCallbacks{}
			env.RegisterDelayedCallback(func() {
				env.Env().UpdateWorkflow(workflow.ApprovalUpdateName, "u-1", cb, decision)
			}, time.Hour)

			env.ExecuteWorkflow(approvalWorkflow, workflow.ApprovalRequest{
				ApprovalID: "req-1", Timeout: 4 * time.Hour, Approvers: []string{"alice"},
			})

			var result approvalWorkflowResult
			require.NoError(t, env.GetResult(&result))
			require.Error(t, cb.rejectErr, "an invalid decision must be rejected by the validator")
			assert.False(t, cb.accepted)
			assert.True(t, result.TimedOut, "a rejected update must not decide the gate")
		})
	}
}

type twoGateResult struct{ First, Second workflow.ApprovalResult }

func approvalTwoGateWorkflow(ctx goworkflow.Context) (twoGateResult, error) {
	approvals, err := workflow.NewApprovals(ctx)
	if err != nil {
		return twoGateResult{}, err
	}
	var out twoGateResult
	if out.First, err = approvals.Wait(ctx, workflow.ApprovalRequest{ApprovalID: "legal", Timeout: 24 * time.Hour}); err != nil {
		return out, err
	}
	out.Second, err = approvals.Wait(ctx, workflow.ApprovalRequest{ApprovalID: "finance", Timeout: 24 * time.Hour})
	return out, err
}

func TestApprovals_EarlyDecisionKeptForItsGate(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	// Finance decides while the workflow is still waiting for legal.
	approvalSignalAt(env, time.Hour, workflow.ApprovalResult{ApprovalID: "finance", Approved: true, ApproverID: "cfo"})
	approvalSignalAt(env, 2*time.Hour, workflow.ApprovalResult{ApprovalID: "legal", Approved: true, ApproverID: "counsel"})

	env.ExecuteWorkflow(approvalTwoGateWorkflow)

	var out twoGateResult
	require.NoError(t, env.GetResult(&out))
	assert.True(t, out.First.Approved)
	assert.Equal(t, "counsel", out.First.ApproverID)
	assert.True(t, out.Second.Approved, "the early finance decision must be applied when its gate opens")
	assert.Equal(t, "cfo", out.Second.ApproverID)
	assert.False(t, out.Second.TimedOut)
}

func approvalSequentialWorkflow(ctx goworkflow.Context) (twoGateResult, error) {
	var out twoGateResult
	var err error
	if out.First, err = workflow.WaitForApproval(ctx, workflow.ApprovalRequest{ApprovalID: "a", Timeout: time.Hour}); err != nil {
		return out, err
	}
	out.Second, err = workflow.WaitForApproval(ctx, workflow.ApprovalRequest{ApprovalID: "b", Timeout: time.Hour})
	return out, err
}

func TestWaitForApproval_CalledTwiceInOneWorkflow(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	approvalSignalAt(env, 10*time.Minute, workflow.ApprovalResult{ApprovalID: "a", Approved: true, ApproverID: "p"})
	cb := &approvalUpdateCallbacks{}
	env.RegisterDelayedCallback(func() {
		env.Env().UpdateWorkflow(workflow.ApprovalUpdateName, "u-b", cb,
			workflow.ApprovalResult{ApprovalID: "b", Approved: true, ApproverID: "q"})
	}, 20*time.Minute)

	env.ExecuteWorkflow(approvalSequentialWorkflow)

	var out twoGateResult
	require.NoError(t, env.GetResult(&out))
	assert.True(t, out.First.Approved)
	require.NoError(t, cb.rejectErr, "the second gate's update handler must be registered")
	assert.True(t, out.Second.Approved)
}

func TestWaitForApproval_WorkflowCancelled_ReturnsError(t *testing.T) {
	env := tctest.NewTestEnvironment(t)
	defer env.Cleanup()

	env.RegisterDelayedCallback(env.Env().CancelWorkflow, time.Hour)
	env.ExecuteWorkflow(approvalWorkflow, workflow.ApprovalRequest{ApprovalID: "req-1", Timeout: 48 * time.Hour})

	require.Error(t, env.GetError())
	assert.Contains(t, env.GetError().Error(), "canceled")
}
