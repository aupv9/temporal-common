package observability_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/observability"
)

// sample is a flattened view of one exported series.
type sample struct {
	labels    map[string]string
	counter   float64
	gauge     float64
	histCount uint64
	histSum   float64
	bounds    []float64
}

// gather returns every exported series grouped by metric name.
func gather(t *testing.T, reg *prometheus.Registry) map[string][]sample {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	out := map[string][]sample{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			s := sample{labels: map[string]string{}}
			for _, lp := range m.GetLabel() {
				s.labels[lp.GetName()] = lp.GetValue()
			}
			s.counter = m.GetCounter().GetValue()
			s.gauge = m.GetGauge().GetValue()
			s.histCount = m.GetHistogram().GetSampleCount()
			s.histSum = m.GetHistogram().GetSampleSum()
			for _, b := range m.GetHistogram().GetBucket() {
				s.bounds = append(s.bounds, b.GetUpperBound())
			}
			out[mf.GetName()] = append(out[mf.GetName()], s)
		}
	}
	return out
}

// only returns the single series of a metric, failing if there isn't exactly one.
func only(t *testing.T, all map[string][]sample, name string) sample {
	t.Helper()
	series, ok := all[name]
	require.Truef(t, ok, "metric %q not exported; got %v", name, keys(all))
	require.Lenf(t, series, 1, "metric %q", name)
	return series[0]
}

func keys(m map[string][]sample) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

var sdkTags = map[string]string{
	"namespace":     "default",
	"task_queue":    "orders-tq",
	"workflow_type": "ProcessRequestWorkflow",
}

// ---------------------------------------------------------------------------
// Unit tests
// ---------------------------------------------------------------------------

func TestHandler_ExportsSDKMetricNamesWithLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := observability.NewPrometheusMetricsHandler(reg).WithTags(sdkTags)

	// Names exactly as go.temporal.io/sdk internal/common/metrics/constants.go emits them.
	h.Counter("temporal_workflow_completed").Inc(1)
	h.Counter("temporal_workflow_completed").Inc(2)
	h.Gauge("temporal_worker_task_slots_available").Update(7)
	h.Timer("temporal_activity_execution_latency").Record(1500 * time.Millisecond)

	all := gather(t, reg)

	completed := only(t, all, "temporal_workflow_completed")
	assert.Equal(t, 3.0, completed.counter)
	assert.Equal(t, sdkTags, completed.labels, "SDK tags must become Prometheus labels")

	assert.Equal(t, 7.0, only(t, all, "temporal_worker_task_slots_available").gauge)

	latency := only(t, all, "temporal_activity_execution_latency")
	assert.Equal(t, uint64(1), latency.histCount)
	assert.InDelta(t, 1.5, latency.histSum, 1e-9, "timers must be recorded in seconds")
	assert.Equal(t, observability.LatencyBuckets, latency.bounds)

	// The old pre-registered names that the SDK never emits must be gone.
	assert.NotContains(t, all, "temporal_workflow_completed_total")
	assert.NotContains(t, all, "temporal_workflow_started_total")
}

func TestHandler_LatencyBucketsSpanMillisecondsToOneHour(t *testing.T) {
	b := observability.LatencyBuckets
	require.NotEmpty(t, b)
	assert.LessOrEqual(t, b[0], 0.001)
	assert.GreaterOrEqual(t, b[len(b)-1], 3600.0)
}

func TestHandler_UntaggedMetricHasNoLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	observability.NewPrometheusMetricsHandler(reg).Counter("temporal_worker_start").Inc(1)

	s := only(t, gather(t, reg), "temporal_worker_start")
	assert.Empty(t, s.labels)
	assert.Equal(t, 1.0, s.counter)
}

func TestHandler_InvalidTagKeysAreSanitized(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := observability.NewPrometheusMetricsHandler(reg).WithTags(map[string]string{
		"task-queue": "tq",
		"9lives":     "cat",
		"__reserved": "r",
	})
	h.Counter("temporal_request").Inc(1)

	s := only(t, gather(t, reg), "temporal_request")
	assert.Equal(t, map[string]string{
		"task_queue": "tq",
		"_9lives":    "cat",
		"_reserved":  "r",
	}, s.labels)
}

func TestHandler_WithTagsDoesNotMutateParent(t *testing.T) {
	reg := prometheus.NewRegistry()
	parent := observability.NewPrometheusMetricsHandler(reg).WithTags(map[string]string{"namespace": "a"})
	_ = parent.WithTags(map[string]string{"namespace": "b"})
	parent.Counter("temporal_request").Inc(1)

	s := only(t, gather(t, reg), "temporal_request")
	assert.Equal(t, "a", s.labels["namespace"])
}

// ---------------------------------------------------------------------------
// Failure scenarios
// ---------------------------------------------------------------------------

func TestHandler_TagSetMismatchOnSameMetric_MapsOntoRegisteredLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	root := observability.NewPrometheusMetricsHandler(reg)

	assert.NotPanics(t, func() {
		root.WithTags(map[string]string{"operation": "Poll"}).Counter("temporal_request").Inc(1)
		// Different tag-key set: extra keys dropped, missing label → "".
		root.WithTags(map[string]string{"namespace": "default", "client_name": "x"}).Counter("temporal_request").Inc(1)
		root.Counter("temporal_request").Inc(1)
	})

	series := gather(t, reg)["temporal_request"]
	byOp := map[string]float64{}
	for _, s := range series {
		require.Equal(t, []string{"operation"}, labelNames(s), "label set is fixed at first registration")
		byOp[s.labels["operation"]] = s.counter
	}
	assert.Equal(t, map[string]float64{"Poll": 1, "": 2}, byOp)
}

func labelNames(s sample) []string {
	out := make([]string, 0, len(s.labels))
	for k := range s.labels {
		out = append(out, k)
	}
	return out
}

func TestHandler_NegativeCounterDelta_IsIgnoredNotPanic(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := observability.NewPrometheusMetricsHandler(reg).Counter("temporal_poller_start")

	assert.NotPanics(t, func() { c.Inc(-5) })
	c.Inc(2)

	assert.Equal(t, 2.0, only(t, gather(t, reg), "temporal_poller_start").counter)
}

func TestHandler_NameClashWithDifferentType_RecordsRegistrationError(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := observability.NewPrometheusMetricsHandler(reg)

	assert.NotPanics(t, func() {
		h.Counter("temporal_clash").Inc(1)
		h.Gauge("temporal_clash").Update(42) // same name, different type
	})

	all := gather(t, reg)
	assert.Equal(t, 1.0, only(t, all, "temporal_clash").counter, "first registration wins")
	errs := only(t, all, "temporal_common_metric_registration_errors_total")
	assert.Equal(t, "temporal_clash", errs.labels["metric"])
	assert.Equal(t, 1.0, errs.counter)
}

func TestHandler_NameClashWithForeignCollector_DoesNotPanic(t *testing.T) {
	reg := prometheus.NewRegistry()
	// Something else in the process already owns this name with other labels.
	reg.MustRegister(prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "temporal_request", Help: "foreign"}, []string{"zzz"}))

	h := observability.NewPrometheusMetricsHandler(reg).WithTags(sdkTags)
	assert.NotPanics(t, func() { h.Counter("temporal_request").Inc(1) })

	errs := only(t, gather(t, reg), "temporal_common_metric_registration_errors_total")
	assert.Equal(t, "temporal_request", errs.labels["metric"])
}

func TestHandler_SecondHandlerOnSameRegistry_ReusesCollector(t *testing.T) {
	reg := prometheus.NewRegistry()
	h1 := observability.NewPrometheusMetricsHandler(reg).WithTags(sdkTags)
	h2 := observability.NewPrometheusMetricsHandler(reg).WithTags(sdkTags)

	h1.Counter("temporal_workflow_failed").Inc(1)
	h2.Counter("temporal_workflow_failed").Inc(1)

	all := gather(t, reg)
	assert.Equal(t, 2.0, only(t, all, "temporal_workflow_failed").counter)
	assert.NotContains(t, all, "temporal_common_metric_registration_errors_total")
}

func TestHandler_NilRegistry_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		h := observability.NewPrometheusMetricsHandler(nil)
		h.Counter("temporal_worker_start").Inc(1)
		h.Gauge("temporal_num_pollers").Update(1)
		h.Timer("temporal_request_latency").Record(time.Millisecond)
	})
}

func TestHandler_ConcurrentUse(t *testing.T) {
	reg := prometheus.NewRegistry()
	root := observability.NewPrometheusMetricsHandler(reg)

	const goroutines, iterations = 32, 300
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			h := root.WithTags(map[string]string{"task_queue": fmt.Sprintf("tq-%d", g%4)})
			for i := 0; i < iterations; i++ {
				h.Counter("temporal_activity_execution_failed").Inc(1)
				h.Gauge("temporal_worker_task_slots_available").Update(float64(i))
				h.Timer("temporal_activity_execution_latency").Record(time.Millisecond)
				// New metric names created concurrently from many goroutines.
				root.Counter(fmt.Sprintf("temporal_dynamic_%d", i%10)).Inc(1)
			}
		}(g)
	}
	wg.Wait()

	all := gather(t, reg)
	var total float64
	for _, s := range all["temporal_activity_execution_failed"] {
		total += s.counter
	}
	assert.Equal(t, float64(goroutines*iterations), total)
	assert.Len(t, all["temporal_activity_execution_failed"], 4, "one series per task_queue label value")
	for i := 0; i < 10; i++ {
		assert.Equal(t, float64(goroutines*iterations/10), only(t, all, fmt.Sprintf("temporal_dynamic_%d", i)).counter)
	}
	assert.NotContains(t, all, "temporal_common_metric_registration_errors_total")
}

// ---------------------------------------------------------------------------
// Workflow test — metrics flowing through the real SDK pipeline
// ---------------------------------------------------------------------------

func appMetricsActivity(ctx context.Context) error {
	activity.GetMetricsHandler(ctx).Counter("app_activity_calls").Inc(1)
	return nil
}

func appMetricsWorkflow(ctx workflow.Context) error {
	workflow.GetMetricsHandler(ctx).Counter("app_workflow_calls").Inc(1)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	return workflow.ExecuteActivity(ctx, appMetricsActivity).Get(ctx, nil)
}

// The SDK test environment does not emit the SDK's internal worker metrics
// (temporal_workflow_completed etc. come from the real worker's task handlers),
// but it does route workflow/activity metrics through the configured handler
// with SDK-applied tags — which proves the SDK → handler → registry pipeline.
func TestHandler_SDKTestEnvironment_ExportsWorkflowAndActivityMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	var suite testsuite.WorkflowTestSuite
	suite.SetMetricsHandler(observability.NewPrometheusMetricsHandler(reg))
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(appMetricsActivity)

	env.ExecuteWorkflow(appMetricsWorkflow)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	all := gather(t, reg)
	assert.Equal(t, 1.0, only(t, all, "app_workflow_calls").counter)

	act := only(t, all, "app_activity_calls")
	assert.Equal(t, 1.0, act.counter)
	assert.Equal(t, "appMetricsActivity", act.labels["activity_type"], "SDK-applied tags must become labels")
	assert.Equal(t, "appMetricsWorkflow", act.labels["workflow_type"])
	assert.NotEmpty(t, act.labels["task_queue"])
}
