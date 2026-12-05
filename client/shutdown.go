package client

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// tracingFlushTimeout bounds the span flush that runs after the worker has
// drained. It gets its own budget because worker.Stop may consume the whole
// ShutdownTimeout.
const tracingFlushTimeout = 5 * time.Second

// Start launches the Temporal worker and blocks until ctx is cancelled or
// SIGTERM/SIGINT is received, then shuts down gracefully (see Shutdown).
//
// Typical usage:
//
//	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
//	defer stop()
//	if err := engine.Start(ctx); err != nil {
//	    log.Fatal(err)
//	}
func (e *Engine) Start(ctx context.Context) error {
	if err := e.worker.Start(); err != nil {
		return err
	}
	e.logger.Info("temporal worker started",
		zap.String("taskQueue", e.config.TaskQueue),
		zap.String("namespace", e.config.Namespace),
		zap.String("hostPort", e.config.HostPort),
	)

	// SLA monitors must stop on any shutdown trigger, including OS signals that
	// leave ctx itself uncancelled.
	monitorCtx, stopMonitors := context.WithCancel(ctx)
	defer stopMonitors()
	e.startSLAMonitors(monitorCtx)

	// Listen for context cancellation or OS signals.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	select {
	case <-ctx.Done():
		e.logger.Info("context cancelled, shutting down")
	case sig := <-sigCh:
		e.logger.Info("received signal, shutting down", zap.String("signal", sig.String()))
	}

	stopMonitors()
	// ctx is already done here; tracing flush needs a live context.
	return e.Shutdown(context.Background())
}

// Shutdown stops the worker, closes the client and flushes tracing. It is safe
// to call more than once and from Start; only the first call does the work.
//
// Order and budgets:
//  1. worker.Stop waits up to Config.ShutdownTimeout for in-flight activities
//     (WorkerStopTimeout), then cancels the rest.
//  2. The Temporal client is closed.
//  3. Pending spans are flushed within tracingFlushTimeout (5s), further
//     bounded by ctx's deadline if it has one. This budget starts after the
//     worker drain, so a slow drain cannot leave the flush with an expired context.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.shutdownOnce.Do(func() {
		e.logger.Info("stopping worker", zap.Duration("drainTimeout", e.config.ShutdownTimeout))
		e.worker.Stop() // blocks up to WorkerStopTimeout
		e.logger.Info("worker stopped")

		e.client.Close()
		e.logger.Info("temporal client closed")

		flushCtx, cancel := context.WithTimeout(ctx, tracingFlushTimeout)
		defer cancel()
		if err := e.tracingShutdown(flushCtx); err != nil {
			e.logger.Warn("tracing shutdown error", zap.Error(err))
		}

		_ = e.logger.Sync()
	})
	return nil
}

// DrainTimeout returns the configured shutdown drain period.
// Useful for health check endpoints that need to report "shutting down" status.
func (e *Engine) DrainTimeout() time.Duration {
	return e.config.ShutdownTimeout
}
