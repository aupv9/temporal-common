package client

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func tracedActivity(_ context.Context) (string, error) { return "ok", nil }

func tracedWorkflow(ctx workflow.Context) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var out string
	err := workflow.ExecuteActivity(ctx, tracedActivity).Get(ctx, &out)
	return out, err
}

// The interceptor New adds (contrib/opentelemetry v0.5.0, built the same way
// as in buildClientOptions) must produce workflow and activity spans with the
// SDK version this module uses.
func TestTemporalTracingInterceptor_ProducesWorkflowAndActivitySpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	tracing, err := temporalotel.NewTracingInterceptor(temporalotel.TracerOptions{Tracer: tp.Tracer(tracerName)})
	require.NoError(t, err)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{Interceptors: []interceptor.WorkerInterceptor{tracing}})
	env.RegisterActivity(tracedActivity)
	env.ExecuteWorkflow(tracedWorkflow)
	require.NoError(t, env.GetWorkflowError())

	var names []string
	for _, s := range recorder.Ended() {
		names = append(names, s.Name())
	}
	joined := strings.Join(names, ",")
	assert.Contains(t, joined, "RunWorkflow:tracedWorkflow", "spans: %v", names)
	assert.Contains(t, joined, "RunActivity:tracedActivity", "spans: %v", names)
}
