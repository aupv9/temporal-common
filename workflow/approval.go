package workflow

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"
)

const (
	approvalSignalName = "approval-signal"
	approvalUpdateName = "approval-update"
)

// ApprovalSignalName is the Temporal signal name for approval decisions.
// Prefer SubmitApproval (workflow Update): a signal cannot tell the sender
// whether the decision was accepted.
const ApprovalSignalName = approvalSignalName

// ApprovalUpdateName is the Temporal update name for approval decisions.
// SubmitApproval uses it; invalid decisions are rejected synchronously and
// never written to the workflow history.
const ApprovalUpdateName = approvalUpdateName

// ApprovalRequest describes a human approval gate inside a workflow.
type ApprovalRequest struct {
	// ApprovalID is the unique identifier for this approval (e.g. the request or
	// entity ID). Decisions are matched to the gate by this ID.
	ApprovalID string

	// Description is a human-readable label shown in approval UIs.
	Description string

	// Timeout is how long to wait before treating no response as a rejection.
	// Use 48*time.Hour for standard business approval SLAs.
	Timeout time.Duration

	// Metadata is arbitrary key-value data forwarded to the approval system.
	Metadata map[string]string

	// Approvers, if non-empty, lists the only ApproverIDs allowed to decide.
	// Decisions from anyone else are rejected (Update) or ignored (signal).
	Approvers []string

	// EscalateAfter, if > 0 and < Timeout, calls OnEscalate once when no
	// decision has arrived after this long. The gate keeps waiting afterwards.
	EscalateAfter time.Duration

	// OnEscalate runs inside the workflow (it must be deterministic; schedule an
	// activity to notify people). Not serialised.
	OnEscalate func(ctx workflow.Context, req ApprovalRequest) `json:"-"`
}

// ApprovalResult is an approval decision (signal/update payload) and the
// outcome returned by WaitForApproval.
type ApprovalResult struct {
	// ApprovalID identifies the gate this decision is for. Always set it:
	// a decision without an ID is only accepted when exactly one gate is
	// waiting (legacy senders).
	ApprovalID string

	// Approved is true when the approver accepted, false for rejection or timeout.
	Approved bool

	// ApproverID identifies who acted on the request (user ID, service account).
	ApproverID string

	// Comment is an optional free-text note from the approver.
	Comment string

	// ApprovedAt is the workflow time of the approval decision (deterministic).
	ApprovedAt time.Time

	// TimedOut is true when the approval window expired with no response.
	TimedOut bool
}

// WaitForApproval blocks until a decision for req.ApprovalID arrives (signal
// or Update) or the timeout elapses. Timeout is not an error: it returns
// ApprovalResult{TimedOut: true}. It returns an error only for an invalid
// request or when the workflow is cancelled while waiting.
//
// WaitForApproval handles one gate at a time: decisions for other approval
// IDs that arrive while it waits are discarded. For workflows with several
// gates, create an Approvals with NewApprovals at the start of the workflow.
// Do not mix the two in one workflow.
//
// Send a decision from outside the workflow with SubmitApproval (recommended)
// or by signalling ApprovalSignalName with an ApprovalResult.
func WaitForApproval(ctx workflow.Context, req ApprovalRequest) (ApprovalResult, error) {
	if err := validateApprovalRequest(req); err != nil {
		return ApprovalResult{}, err
	}
	scope, cancel := workflow.WithCancel(ctx)
	defer cancel()

	a, err := newApprovals(scope)
	if err != nil {
		return ApprovalResult{}, err
	}
	result, err := a.Wait(scope, req)
	if n := len(a.early) + len(a.unaddressed); n > 0 {
		workflow.GetLogger(ctx).Warn("approval: discarding decisions for other gates — use NewApprovals for multiple gates",
			"approvalID", req.ApprovalID, "discarded", n)
	}
	return result, err
}

// Approvals coordinates several approval gates in one workflow execution.
// Create it once, at the start of the workflow, before any gate opens:
//
//	approvals, err := temporalcommon.NewApprovals(ctx)
//	...
//	first, err := approvals.Wait(ctx, temporalcommon.ApprovalRequest{ApprovalID: "legal", ...})
//	second, err := approvals.Wait(ctx, temporalcommon.ApprovalRequest{ApprovalID: "finance", ...})
//
// A decision that arrives by signal before its gate opens is kept and applied
// when that gate opens. Gates may also wait concurrently (workflow.Go).
type Approvals struct {
	pending     map[string]*approvalGate // gates currently waiting, by ApprovalID
	early       map[string]ApprovalResult
	unaddressed []ApprovalResult // legacy decisions without ApprovalID
}

type approvalGate struct {
	req     ApprovalRequest
	decided bool
	result  ApprovalResult
}

// NewApprovals registers the approval signal and update handlers and returns
// the coordinator. Call it once per workflow execution.
func NewApprovals(ctx workflow.Context) (*Approvals, error) {
	return newApprovals(ctx)
}

func newApprovals(ctx workflow.Context) (*Approvals, error) {
	a := &Approvals{
		pending: make(map[string]*approvalGate),
		early:   make(map[string]ApprovalResult),
	}
	err := workflow.SetUpdateHandlerWithOptions(ctx, approvalUpdateName,
		func(ctx workflow.Context, d ApprovalResult) (ApprovalResult, error) {
			g, err := a.gateFor(d)
			if err == nil {
				err = g.decide(ctx, d)
			}
			if err != nil {
				return ApprovalResult{}, err
			}
			return g.result, nil
		},
		workflow.UpdateHandlerOptions{
			Validator: func(ctx workflow.Context, d ApprovalResult) error {
				g, err := a.gateFor(d)
				if err != nil {
					return err
				}
				return g.check(d)
			},
		})
	if err != nil {
		return nil, fmt.Errorf("approval: register update handler: %w", err)
	}

	signals := workflow.GetSignalChannel(ctx, approvalSignalName)
	workflow.Go(ctx, func(ctx workflow.Context) {
		for {
			var d ApprovalResult
			sel := workflow.NewSelector(ctx)
			sel.AddReceive(signals, func(ch workflow.ReceiveChannel, _ bool) { ch.Receive(ctx, &d) })
			sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
			sel.Select(ctx)
			if ctx.Err() != nil {
				return
			}
			a.onSignal(ctx, d)
		}
	})
	return a, nil
}

// Wait blocks until a decision for req.ApprovalID arrives or req.Timeout
// elapses; see WaitForApproval for the result semantics.
func (a *Approvals) Wait(ctx workflow.Context, req ApprovalRequest) (ApprovalResult, error) {
	if err := validateApprovalRequest(req); err != nil {
		return ApprovalResult{}, err
	}
	if _, dup := a.pending[req.ApprovalID]; dup {
		return ApprovalResult{}, fmt.Errorf("approval: gate %q is already waiting", req.ApprovalID)
	}
	logger := workflow.GetLogger(ctx)
	g := &approvalGate{req: req}

	// Decisions that arrived before the gate opened.
	if d, ok := a.early[req.ApprovalID]; ok {
		delete(a.early, req.ApprovalID)
		a.apply(ctx, g, d)
	}
	for !g.decided && len(a.unaddressed) > 0 {
		d := a.unaddressed[0]
		a.unaddressed = a.unaddressed[1:]
		a.apply(ctx, g, d)
	}
	if g.decided {
		return g.result, nil
	}

	a.pending[req.ApprovalID] = g
	defer delete(a.pending, req.ApprovalID)
	logger.Info("approval: waiting", "approvalID", req.ApprovalID, "timeout", req.Timeout.String())

	decided := func() bool { return g.decided }
	remaining := req.Timeout
	if req.EscalateAfter > 0 && req.EscalateAfter < req.Timeout && req.OnEscalate != nil {
		ok, err := workflow.AwaitWithTimeout(ctx, req.EscalateAfter, decided)
		if err != nil {
			return ApprovalResult{}, err
		}
		if !ok {
			logger.Warn("approval: escalating", "approvalID", req.ApprovalID, "after", req.EscalateAfter.String())
			req.OnEscalate(ctx, req)
		}
		remaining -= req.EscalateAfter
	}
	if !g.decided {
		ok, err := workflow.AwaitWithTimeout(ctx, remaining, decided)
		if err != nil {
			return ApprovalResult{}, err
		}
		if !ok {
			logger.Warn("approval: timed out", "approvalID", req.ApprovalID, "timeout", req.Timeout.String())
			return ApprovalResult{ApprovalID: req.ApprovalID, TimedOut: true}, nil
		}
	}
	logger.Info("approval: decided", "approvalID", req.ApprovalID,
		"approved", g.result.Approved, "approverID", g.result.ApproverID)
	return g.result, nil
}

// onSignal routes a decision delivered by signal to its gate, or keeps it
// until the gate opens.
func (a *Approvals) onSignal(ctx workflow.Context, d ApprovalResult) {
	if d.ApprovalID == "" {
		switch len(a.pending) {
		case 0:
			a.unaddressed = append(a.unaddressed, d)
		case 1:
			for _, g := range a.pending {
				a.apply(ctx, g, d)
			}
		default:
			workflow.GetLogger(ctx).Warn("approval: ignoring decision without ApprovalID — several gates are waiting",
				"approverID", d.ApproverID)
		}
		return
	}
	if g, ok := a.pending[d.ApprovalID]; ok {
		a.apply(ctx, g, d)
		return
	}
	if _, dup := a.early[d.ApprovalID]; dup {
		workflow.GetLogger(ctx).Warn("approval: ignoring duplicate early decision", "approvalID", d.ApprovalID)
		return
	}
	a.early[d.ApprovalID] = d
}

func (a *Approvals) apply(ctx workflow.Context, g *approvalGate, d ApprovalResult) {
	if err := g.decide(ctx, d); err != nil {
		workflow.GetLogger(ctx).Warn("approval: ignoring decision", "approvalID", g.req.ApprovalID,
			"approverID", d.ApproverID, "reason", err.Error())
	}
}

// gateFor finds the waiting gate an Update decision is addressed to.
func (a *Approvals) gateFor(d ApprovalResult) (*approvalGate, error) {
	if d.ApprovalID == "" {
		if len(a.pending) == 1 {
			for _, g := range a.pending {
				return g, nil
			}
		}
		return nil, fmt.Errorf("approval: ApprovalID is required (%d gates waiting)", len(a.pending))
	}
	g, ok := a.pending[d.ApprovalID]
	if !ok {
		return nil, fmt.Errorf("approval: no gate %q is waiting", d.ApprovalID)
	}
	return g, nil
}

// check validates a decision for this gate without changing state.
func (g *approvalGate) check(d ApprovalResult) error {
	if g.decided {
		return fmt.Errorf("approval: gate %q is already decided", g.req.ApprovalID)
	}
	if d.ApprovalID != "" && d.ApprovalID != g.req.ApprovalID {
		return fmt.Errorf("approval: decision is for %q, gate is %q", d.ApprovalID, g.req.ApprovalID)
	}
	if len(g.req.Approvers) > 0 && !contains(g.req.Approvers, d.ApproverID) {
		return fmt.Errorf("approval: %q is not an allowed approver for %q", d.ApproverID, g.req.ApprovalID)
	}
	return nil
}

func (g *approvalGate) decide(ctx workflow.Context, d ApprovalResult) error {
	if err := g.check(d); err != nil {
		return err
	}
	d.ApprovalID = g.req.ApprovalID
	d.ApprovedAt = workflow.Now(ctx)
	d.TimedOut = false
	g.result = d
	g.decided = true
	return nil
}

func validateApprovalRequest(req ApprovalRequest) error {
	if req.ApprovalID == "" {
		return fmt.Errorf("WaitForApproval: ApprovalID is required")
	}
	if req.Timeout <= 0 {
		return fmt.Errorf("WaitForApproval: Timeout must be positive")
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// SubmitApproval delivers an approval decision through the workflow Update API
// and waits until the workflow has recorded it. Unlike a signal, an invalid
// decision — no gate waiting for decision.ApprovalID, approver not allowed,
// gate already decided — is rejected with an error and never reaches history.
func SubmitApproval(ctx context.Context, c client.Client, workflowID string, decision ApprovalResult) (ApprovalResult, error) {
	h, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   workflowID,
		UpdateName:   approvalUpdateName,
		Args:         []interface{}{decision},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return ApprovalResult{}, fmt.Errorf("submit approval for %q: %w", workflowID, err)
	}
	var out ApprovalResult
	if err := h.Get(ctx, &out); err != nil {
		return ApprovalResult{}, fmt.Errorf("submit approval for %q: %w", workflowID, err)
	}
	return out, nil
}
