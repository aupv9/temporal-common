package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"
	"go.uber.org/zap"

	"github.com/aupv9/temporal-common/observability"
)

// fakeWorker records what the Engine forwards to the SDK worker.
type fakeWorker struct {
	worker.Worker // unimplemented methods panic if called
	startErr      error
	starts, stops atomic.Int32
	registered    []string
}

func (w *fakeWorker) Start() error { w.starts.Add(1); return w.startErr }
func (w *fakeWorker) Stop()        { w.stops.Add(1) }
func (w *fakeWorker) RegisterWorkflow(any) {
	w.registered = append(w.registered, "workflow")
}
func (w *fakeWorker) RegisterWorkflowWithOptions(_ any, o sdkworkflow.RegisterOptions) {
	w.registered = append(w.registered, "workflow:"+o.Name)
}
func (w *fakeWorker) RegisterActivity(any) {
	w.registered = append(w.registered, "activity")
}

func nopLogger() *Engine { return &Engine{logger: observability.NewZapLogger(zap.NewNop())} }

func TestNew_RejectsInvalidConfigBeforeDialing(t *testing.T) {
	apiKey := func(context.Context) (string, error) { return "key", nil }
	for name, cfg := range map[string]Config{
		"no task queue":        {},
		"API key and key func": {TaskQueue: "tq", APIKey: "key", APIKeyFunc: apiKey},
		"half versioning":      {TaskQueue: "tq", Versioning: VersioningConfig{BuildID: "b1"}},
		"missing CA file":      {TaskQueue: "tq", TLS: &TLSConfig{CAFile: "/nonexistent/ca.pem"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := New(cfg)
			assert.Error(t, err)
			assert.Nil(t, e)
		})
	}
}

func TestEngine_Accessors(t *testing.T) {
	c := mocks.NewClient(t)
	logger := observability.NewZapLogger(zap.NewNop())
	e := &Engine{client: c, logger: logger, config: Config{TaskQueue: "orders", ShutdownTimeout: 45 * time.Second}}

	assert.Same(t, c, e.Client())
	assert.Same(t, logger, e.Logger())
	assert.Equal(t, "orders", e.TaskQueue())
	assert.Equal(t, 45*time.Second, e.DrainTimeout())
}

func TestEngine_RegisterForwardsToTheWorker(t *testing.T) {
	w := &fakeWorker{}
	e := &Engine{worker: w}

	e.RegisterWorkflow(testWorkflow)
	e.RegisterWorkflowWithOptions(testWorkflow, sdkworkflow.RegisterOptions{Name: "Pinned"})
	e.RegisterActivity(testWorkflow)

	assert.Equal(t, []string{"workflow", "workflow:Pinned", "activity"}, w.registered)
}

func TestEngine_StartOrAttachUsesTheEngineTaskQueue(t *testing.T) {
	c := mocks.NewClient(t)
	run := mocks.NewWorkflowRun(t)
	run.On("GetID").Return(testWorkflowID)
	run.On("GetRunID").Return("run-1")
	var opts sdkclient.StartWorkflowOptions
	expectExecute(c, &opts, run, nil)
	e := &Engine{client: c, config: Config{TaskQueue: "orders"}}

	h, err := e.StartOrAttach(context.Background(), testWorkflowID, testWorkflow, "arg")

	require.NoError(t, err)
	assert.Equal(t, "run-1", h.RunID)
	assert.Equal(t, "orders", opts.TaskQueue)
}

func TestHealthCheck(t *testing.T) {
	unavailable := errors.New("connection refused")
	c := mocks.NewClient(t)
	c.On("CheckHealth", mock.Anything, mock.Anything).Return(&sdkclient.CheckHealthResponse{}, nil).Once()
	c.On("CheckHealth", mock.Anything, mock.Anything).Return(nil, unavailable).Once()
	e := &Engine{client: c}

	assert.NoError(t, e.HealthCheck(context.Background()))
	assert.ErrorIs(t, e.HealthCheck(context.Background()), unavailable)
}

func TestStart_ShutsDownWhenTheContextIsCancelled(t *testing.T) {
	w := &fakeWorker{}
	e := newShutdownTestEngine(t, w, func(context.Context) error { return nil }) // expects client.Close once
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- e.Start(ctx) }()
	require.Eventually(t, func() bool { return w.starts.Load() == 1 }, 5*time.Second, time.Millisecond)
	assert.Zero(t, w.stops.Load(), "the worker runs until the context is cancelled")
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
	assert.Equal(t, int32(1), w.stops.Load())
}

func TestStart_ReturnsTheWorkerStartError(t *testing.T) {
	w := &fakeWorker{startErr: errors.New("workflow registered twice")}
	e := nopLogger()
	e.worker, e.client = w, mocks.NewClient(t) // no Close expected: nothing was started

	assert.ErrorContains(t, e.Start(context.Background()), "registered twice")
	assert.Zero(t, w.stops.Load())
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestServeMetrics_ServesMetricsAndHealthUntilCancelled(t *testing.T) {
	reg := prometheus.NewRegistry()
	completed := prometheus.NewCounter(prometheus.CounterOpts{Name: "temporal_workflow_completed"})
	reg.MustRegister(completed)
	completed.Inc()
	e := nopLogger()
	e.metricsRegistry = reg
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- e.ServeMetrics(ctx, addr) }()

	var body string
	require.Eventually(t, func() bool {
		var code int
		code, body = get(t, "http://"+addr+"/metrics")
		return code == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, body, "temporal_workflow_completed 1")
	code, health := get(t, "http://"+addr+"/healthz")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", health)

	cancel()
	assert.NoError(t, <-done)
	code, _ = get(t, "http://"+addr+"/healthz")
	assert.Zero(t, code, "the server is stopped")
}

func TestServeMetrics_Errors(t *testing.T) {
	assert.ErrorContains(t, nopLogger().ServeMetrics(context.Background(), "127.0.0.1:0"), "not enabled")

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()
	e := nopLogger()
	e.metricsRegistry = prometheus.NewRegistry()
	assert.ErrorContains(t, e.ServeMetrics(context.Background(), busy.Addr().String()), "metrics server")
}
