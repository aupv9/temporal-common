package client

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/worker"
	"go.uber.org/zap"

	"github.com/aupv9/temporal-common/observability"
)

func TestBuildWorkerOptions_UsesShutdownTimeoutAsStopTimeout(t *testing.T) {
	cfg := Config{TaskQueue: "tq", ShutdownTimeout: 45 * time.Second}
	cfg.applyDefaults()

	opts := buildWorkerOptions(cfg)

	assert.Equal(t, 45*time.Second, opts.WorkerStopTimeout)
	assert.Equal(t, 5, opts.MaxConcurrentActivityTaskPollers)
	assert.Equal(t, 5, opts.MaxConcurrentWorkflowTaskPollers)
	assert.Equal(t, 100, opts.MaxConcurrentActivityExecutionSize)
}

func TestBuildWorkerOptions_DefaultDrainIsNotZero(t *testing.T) {
	cfg := Config{TaskQueue: "tq"}
	cfg.applyDefaults()

	// SDK default is 0s = cancel in-flight activities immediately on stop.
	assert.Equal(t, 30*time.Second, buildWorkerOptions(cfg).WorkerStopTimeout)
}

// slowStopWorker simulates worker.Stop blocking for the whole drain window.
type slowStopWorker struct {
	worker.Worker // unimplemented methods panic if called
	stopDelay     time.Duration
	stops         atomic.Int32
}

func (w *slowStopWorker) Stop() {
	w.stops.Add(1)
	time.Sleep(w.stopDelay)
}

func newShutdownTestEngine(t *testing.T, w worker.Worker, flush func(context.Context) error) *Engine {
	c := mocks.NewClient(t)
	c.On("Close").Return().Once()
	return &Engine{
		client:          c,
		worker:          w,
		config:          Config{ShutdownTimeout: 20 * time.Millisecond},
		tracingShutdown: flush,
		logger:          observability.NewZapLogger(zap.NewNop()),
	}
}

func TestShutdown_TracingFlushGetsLiveContextAfterSlowDrain(t *testing.T) {
	w := &slowStopWorker{stopDelay: 60 * time.Millisecond} // longer than ShutdownTimeout
	var flushCtxErr error
	flushed := false
	e := newShutdownTestEngine(t, w, func(ctx context.Context) error {
		flushed = true
		flushCtxErr = ctx.Err()
		return nil
	})

	assert.NoError(t, e.Shutdown(context.Background()))

	assert.True(t, flushed, "tracing must be flushed")
	assert.NoError(t, flushCtxErr, "flush context must not be expired by the worker drain")
}

func TestShutdown_IsIdempotent(t *testing.T) {
	w := &slowStopWorker{}
	var flushes atomic.Int32
	e := newShutdownTestEngine(t, w, func(context.Context) error { flushes.Add(1); return nil })

	assert.NoError(t, e.Shutdown(context.Background()))
	assert.NoError(t, e.Shutdown(context.Background()))

	assert.Equal(t, int32(1), w.stops.Load(), "worker stopped once")
	assert.Equal(t, int32(1), flushes.Load(), "tracing flushed once")
	// client.Close is asserted .Once() by the mock.
}
