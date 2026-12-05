//go:build integration

package integration_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

// ---------------------------------------------------------------------------
// Workflows and activities
// ---------------------------------------------------------------------------

type echoActivities struct{}

// Pointer receivers: workflows reference activities through a nil *T method value.

func (*echoActivities) Echo(_ context.Context, s string) (string, error) { return s, nil }

func echoWorkflow(ctx workflow.Context, s string) (string, error) {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	var a *echoActivities
	var out string
	err := workflow.ExecuteActivity(ctx, a.Echo, s).Get(ctx, &out)
	return out, err
}

const finishSignal = "finish"

func waitForFinishWorkflow(ctx workflow.Context) (string, error) {
	workflow.GetSignalChannel(ctx, finishSignal).Receive(ctx, nil)
	return "finished", nil
}

// slowActivities blocks for Duration, honouring cancellation.
type slowActivities struct {
	Duration time.Duration
	started  chan struct{}
	finished atomic.Bool
}

func (a *slowActivities) Slow(ctx context.Context) error {
	close(a.started)
	select {
	case <-time.After(a.Duration):
		a.finished.Store(true)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func slowWorkflow(ctx workflow.Context) error {
	ctx = temporalcommon.WithLongRunningOptions(ctx)
	var a *slowActivities
	return workflow.ExecuteActivity(ctx, a.Slow).Get(ctx, nil)
}

type sagaActivities struct {
	reserved chan struct{}
	released atomic.Int32
}

func (a *sagaActivities) Reserve(context.Context) error { close(a.reserved); return nil }
func (a *sagaActivities) Release(context.Context) error { a.released.Add(1); return nil }

// sagaUntilCancelledWorkflow reserves, then waits until it is cancelled.
func sagaUntilCancelledWorkflow(ctx workflow.Context) error {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	saga := temporalcommon.NewSaga(ctx)
	defer saga.Compensate()

	var a *sagaActivities
	if err := workflow.ExecuteActivity(ctx, a.Reserve).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(a.Release)

	if err := workflow.Await(ctx, func() bool { return false }); err != nil {
		return err
	}
	saga.Complete()
	return nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestEngine_RunsWorkflowAndExportsSDKMetrics(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{
		Metrics: temporalcommon.MetricsConfig{Enabled: true},
	}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(echoWorkflow)
		e.RegisterActivity(&echoActivities{})
	})

	addr := freeAddr(t)
	metricsCtx, stopMetrics := context.WithCancel(ctx)
	defer stopMetrics()
	go func() { _ = engine.ServeMetrics(metricsCtx, addr) }()

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, echoWorkflow, "hello")
	require.NoError(t, err)
	var out string
	require.NoError(t, run.Get(ctx, &out))
	assert.Equal(t, "hello", out)

	// The SDK's own metrics must reach /metrics with their labels.
	tq := `task_queue="` + engine.TaskQueue() + `"`
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		body := scrape(c, "http://"+addr+"/metrics")
		assert.True(c, hasSample(body, "temporal_workflow_completed", tq), "temporal_workflow_completed for %s", tq)
		assert.True(c, hasSample(body, "temporal_activity_execution_latency", tq), "activity latency for %s", tq)
	}, 15*time.Second, 200*time.Millisecond)
}

func scrape(c *assert.CollectT, url string) string {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if !assert.NoError(c, err) {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if !assert.NoError(c, err) {
		return ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	assert.NoError(c, err)
	return string(b)
}

// hasSample reports whether body has a sample of metric (or its histogram
// series) whose labels include label.
func hasSample(body, metric, label string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, metric) && strings.Contains(line, label) {
			return true
		}
	}
	return false
}

func TestStartOrAttach_AgainstRealServer(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(waitForFinishWorkflow)
	})
	id := uniqueName(t)

	first, err := engine.StartOrAttach(ctx, id, waitForFinishWorkflow)
	require.NoError(t, err)
	assert.False(t, first.AlreadyRunning || first.AlreadyClosed, "first call starts a new run")

	again, err := engine.StartOrAttach(ctx, id, waitForFinishWorkflow)
	require.NoError(t, err)
	assert.True(t, again.AlreadyRunning)
	assert.Equal(t, first.RunID, again.RunID)

	require.NoError(t, engine.Client().SignalWorkflow(ctx, id, "", finishSignal, nil))
	var out string
	require.NoError(t, engine.Client().GetWorkflow(ctx, id, first.RunID).Get(ctx, &out))
	assert.Equal(t, "finished", out)

	// A retry after completion must not run the workflow again.
	afterClose, err := engine.StartOrAttach(ctx, id, waitForFinishWorkflow)
	require.NoError(t, err)
	assert.True(t, afterClose.AlreadyClosed)
	assert.Equal(t, first.RunID, afterClose.RunID, "no new run was started")
}

func TestShutdown_LetsInFlightActivityFinish(t *testing.T) {
	ctx := testCtx(t)
	acts := &slowActivities{Duration: 2 * time.Second, started: make(chan struct{})}
	engine := startEngine(t, temporalcommon.Config{ShutdownTimeout: 20 * time.Second}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(slowWorkflow)
		e.RegisterActivity(acts)
	})

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, slowWorkflow)
	require.NoError(t, err)

	select {
	case <-acts.started:
	case <-ctx.Done():
		t.Fatal("activity never started")
	}
	require.NoError(t, engine.Shutdown(ctx))
	assert.True(t, acts.finished.Load(), "Shutdown returned before the in-flight activity finished")

	// The completion reached the server before the client closed.
	assert.Contains(t, eventTypes(ctx, t, run.GetID(), run.GetRunID()),
		enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED)
}

func TestSaga_CompensatesOnCancellation(t *testing.T) {
	ctx := testCtx(t)
	acts := &sagaActivities{reserved: make(chan struct{})}
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(sagaUntilCancelledWorkflow)
		e.RegisterActivity(acts)
	})

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, sagaUntilCancelledWorkflow)
	require.NoError(t, err)

	select {
	case <-acts.reserved:
	case <-ctx.Done():
		t.Fatal("reserve step never ran")
	}
	// Cancel once the step has completed, while the workflow waits;
	// saga_cancel_test.go covers a cancellation that arrives mid-step.
	require.Eventually(t, func() bool {
		for _, et := range eventTypes(ctx, t, run.GetID(), run.GetRunID()) {
			if et == enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED {
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, engine.Client().CancelWorkflow(ctx, run.GetID(), run.GetRunID()))

	err = run.Get(ctx, nil)
	var canceled *temporal.CanceledError
	require.True(t, errors.As(err, &canceled), "workflow ends cancelled, got %v", err)
	assert.Equal(t, int32(1), acts.released.Load(), "compensation must run exactly once after cancellation")
}

func eventTypes(ctx context.Context, t *testing.T, workflowID, runID string) []enumspb.EventType {
	t.Helper()
	var types []enumspb.EventType
	iter := rawClient().GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		e, err := iter.Next()
		require.NoError(t, err)
		types = append(types, e.GetEventType())
	}
	return types
}
