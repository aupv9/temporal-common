package client

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/zap"

	"github.com/aupv9/temporal-common/observability"
)

// Engine is the central facade for a Temporal client + worker.
// Consuming projects create one Engine at startup, register their workflows
// and activities, then call Start.
type Engine struct {
	client          client.Client
	worker          worker.Worker
	config          Config
	tracingShutdown func(context.Context) error
	logger          log.Logger
	syncLogger      func()               // flushes the default zap logger on shutdown; no-op for Config.Logger
	metricsRegistry *prometheus.Registry // non-nil when Metrics.Enabled = true
	slaEntries      []slaEntry           // registered SLA configs, populated by RegisterWorkflowWithSLA
	shutdownOnce    sync.Once            // guards Shutdown so Start + an explicit Shutdown don't double-stop
}

// New creates an Engine from the given Config, wiring in authentication (mTLS
// or API key), payload encryption and observability (Prometheus metrics, OTLP
// tracing with the Temporal tracing interceptor) based on the config.
//
// New validates the config (TaskQueue required, mutually exclusive options)
// and returns an error if the Temporal client cannot be established.
func New(cfg Config) (*Engine, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()

	logger, syncLogger, err := newLogger(cfg)
	if err != nil {
		return nil, err
	}

	clientOpts, extras, err := buildClientOptions(cfg, logger)
	if err != nil {
		return nil, err
	}

	// Create Temporal client
	c, err := client.Dial(clientOpts)
	if err != nil {
		_ = extras.tracingShutdown(context.Background())
		return nil, fmt.Errorf("dial Temporal server at %s: %w", cfg.HostPort, err)
	}

	// Create worker
	w := worker.New(c, cfg.TaskQueue, buildWorkerOptions(cfg))

	return &Engine{
		client:          c,
		worker:          w,
		config:          cfg,
		tracingShutdown: extras.tracingShutdown,
		logger:          logger,
		syncLogger:      syncLogger,
		metricsRegistry: extras.metricsRegistry,
	}, nil
}

// newLogger returns Config.Logger, or a production zap logger (JSON to
// stderr) with the function that flushes it.
func newLogger(cfg Config) (log.Logger, func(), error) {
	if cfg.Logger != nil {
		return cfg.Logger, func() {}, nil
	}
	z, err := zap.NewProduction()
	if err != nil {
		return nil, nil, fmt.Errorf("create zap logger: %w", err)
	}
	return observability.NewZapLogger(z), func() { _ = z.Sync() }, nil
}

// Logger returns the logger the Engine and the Temporal SDK write to:
// Config.Logger, or the default zap logger.
func (e *Engine) Logger() log.Logger {
	return e.logger
}

// buildWorkerOptions maps Config (after applyDefaults) to Temporal worker options.
// WorkerStopTimeout comes from ShutdownTimeout so in-flight activities get the
// configured drain window instead of the SDK default of 0 (cancel immediately).
func buildWorkerOptions(cfg Config) worker.Options {
	opts := worker.Options{
		MaxConcurrentActivityTaskPollers:        cfg.Worker.MaxConcurrentActivityTaskPollers,
		MaxConcurrentWorkflowTaskPollers:        cfg.Worker.MaxConcurrentWorkflowTaskPollers,
		MaxConcurrentActivityExecutionSize:      cfg.Worker.MaxConcurrentActivityExecutionSize,
		MaxConcurrentWorkflowTaskExecutionSize:  cfg.Worker.MaxConcurrentWorkflowTaskExecutionSize,
		MaxConcurrentLocalActivityExecutionSize: cfg.Worker.MaxConcurrentLocalActivityExecutionSize,
		WorkerActivitiesPerSecond:               cfg.Worker.ActivitiesPerSecond,
		TaskQueueActivitiesPerSecond:            cfg.Worker.TaskQueueActivitiesPerSecond,
		WorkerStopTimeout:                       cfg.ShutdownTimeout,
	}
	if v := cfg.Versioning; v.enabled() {
		opts.DeploymentOptions = worker.DeploymentOptions{
			UseVersioning: true,
			Version: worker.WorkerDeploymentVersion{
				DeploymentName: v.DeploymentName,
				BuildID:        v.BuildID,
			},
			DefaultVersioningBehavior: v.DefaultBehavior,
		}
	}
	return opts
}

// RegisterWorkflow registers a workflow function with the Temporal worker.
// Must be called before Start.
func (e *Engine) RegisterWorkflow(w interface{}) {
	e.worker.RegisterWorkflow(w)
}

// RegisterWorkflowWithOptions registers a workflow function with options,
// e.g. a VersioningBehavior that overrides Config.Versioning.DefaultBehavior
// for this workflow type. Must be called before Start.
func (e *Engine) RegisterWorkflowWithOptions(w interface{}, opts workflow.RegisterOptions) {
	e.worker.RegisterWorkflowWithOptions(w, opts)
}

// RegisterActivity registers an activity function or struct with the Temporal worker.
// Must be called before Start.
func (e *Engine) RegisterActivity(a interface{}) {
	e.worker.RegisterActivity(a)
}

// Client returns the underlying Temporal client, for advanced use cases such
// as starting workflows or sending signals from outside a workflow.
func (e *Engine) Client() client.Client {
	return e.client
}

// TaskQueue returns the task queue this Engine's worker is bound to.
func (e *Engine) TaskQueue() string {
	return e.config.TaskQueue
}

// StartOrAttach starts a workflow using the Engine's client and task queue,
// or returns a handle to the already-running execution if one exists for workflowID.
// See client.StartOrAttach for full semantics.
func (e *Engine) StartOrAttach(
	ctx context.Context,
	workflowID string,
	workflowFn interface{},
	args ...interface{},
) (WorkflowHandle, error) {
	return StartOrAttach(ctx, e.client, workflowID, e.config.TaskQueue, workflowFn, args...)
}

// ServeMetrics starts an HTTP server exposing Prometheus metrics at /metrics
// on the given address (e.g. ":9090"). The server runs until ctx is cancelled.
//
// Requires Config.Metrics.Enabled = true. Returns an error immediately if
// metrics are disabled or the listener cannot be bound.
//
// Typical usage:
//
//	go engine.ServeMetrics(ctx, ":9090")
func (e *Engine) ServeMetrics(ctx context.Context, addr string) error {
	if e.metricsRegistry == nil {
		return fmt.Errorf("ServeMetrics: metrics are not enabled — set Config.Metrics.Enabled = true")
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(e.metricsRegistry, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	errCh := make(chan error, 1)
	go func() {
		e.logger.Info("metrics server starting", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("metrics server: %w", err)
	case <-ctx.Done():
		_ = srv.Shutdown(context.Background())
		return nil
	}
}
