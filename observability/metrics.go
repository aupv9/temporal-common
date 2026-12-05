package observability

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.temporal.io/sdk/client"
)

// LatencyBuckets are the histogram buckets (in seconds) used for every Temporal
// timer metric. They span 1ms to 1h so both fast workflow tasks and slow
// activities / end-to-end workflow latencies land in meaningful buckets.
var LatencyBuckets = []float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5,
	1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600,
}

// registrationErrorsMetric counts metrics that could not be registered with the
// Prometheus registry (e.g. a name clash with a different metric type or a
// different label set). Values recorded on such metrics are not exported, so
// alert on this counter being non-zero.
const registrationErrorsMetric = "temporal_common_metric_registration_errors_total"

// NewPrometheusMetricsHandler returns a client.MetricsHandler that exports every
// metric the Temporal SDK emits to the given Prometheus registry. Pass the
// returned handler to client.Options.MetricsHandler.
//
// Metric names are kept exactly as the SDK emits them (e.g.
// "temporal_workflow_completed", "temporal_activity_execution_latency").
// Tags supplied through WithTags become Prometheus labels; label names are
// sanitised to [a-zA-Z_][a-zA-Z0-9_]*. Timers are exported as histograms in
// seconds using LatencyBuckets.
//
// Each metric is registered lazily on first use and its label names are fixed
// at that moment. A later use of the same metric with a different tag-key set
// is mapped onto the registered labels: missing labels get "" and extra tags
// are dropped — it never panics.
//
// If registry is nil, a new private registry is created (prometheus.NewRegistry);
// in that case nothing is exposed unless you serve that registry yourself, so
// production code should always pass the registry it serves on /metrics.
func NewPrometheusMetricsHandler(registry *prometheus.Registry) client.MetricsHandler {
	if registry == nil {
		registry = prometheus.NewRegistry()
	}
	s := &metricsState{
		registry:   registry,
		counters:   make(map[string]*vecEntry[*prometheus.CounterVec]),
		gauges:     make(map[string]*vecEntry[*prometheus.GaugeVec]),
		histograms: make(map[string]*vecEntry[*prometheus.HistogramVec]),
	}
	s.registrationErrors = s.newRegistrationErrorsCounter()
	return &prometheusMetricsHandler{state: s, tags: map[string]string{}}
}

// ---------------------------------------------------------------------------
// Shared state — one per handler tree (all WithTags children share it)
// ---------------------------------------------------------------------------

type vecEntry[V any] struct {
	vec    V
	labels []string // sorted, sanitised label names fixed at registration
}

type metricsState struct {
	registry *prometheus.Registry

	mu         sync.RWMutex
	counters   map[string]*vecEntry[*prometheus.CounterVec]
	gauges     map[string]*vecEntry[*prometheus.GaugeVec]
	histograms map[string]*vecEntry[*prometheus.HistogramVec]

	registrationErrors *prometheus.CounterVec // may be unregistered if registration failed
}

func (s *metricsState) newRegistrationErrorsCounter() *prometheus.CounterVec {
	vec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: registrationErrorsMetric,
		Help: "Metrics that could not be registered with Prometheus; their values are not exported.",
	}, []string{"metric"})
	if err := s.registry.Register(vec); err != nil {
		if existing, ok := existingCollector[*prometheus.CounterVec](err); ok {
			return existing
		}
	}
	return vec
}

func (s *metricsState) recordRegistrationError(name string) {
	if c, err := s.registrationErrors.GetMetricWithLabelValues(name); err == nil {
		c.Inc()
	}
}

// getOrCreate returns the cached vec for name, creating and registering it on
// first use. Double-checked locking keeps the hot path to a single RLock.
func getOrCreate[V prometheus.Collector](
	s *metricsState,
	m map[string]*vecEntry[V],
	name string,
	labelNames func() []string,
	newVec func(name string, labels []string) V,
) *vecEntry[V] {
	s.mu.RLock()
	e, ok := m[name]
	s.mu.RUnlock()
	if ok {
		return e
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := m[name]; ok {
		return e
	}

	labels := labelNames()
	vec := newVec(name, labels)
	if err := s.registry.Register(vec); err != nil {
		if existing, ok := existingCollector[V](err); ok {
			// Same name, labels and help already registered (e.g. a second
			// handler on the same registry) — reuse it so values aggregate.
			vec = existing
		} else {
			// Name clash with a different type or label set: keep recording into
			// the unregistered vec so callers never fail, and surface the problem.
			s.recordRegistrationError(name)
		}
	}
	e = &vecEntry[V]{vec: vec, labels: labels}
	m[name] = e
	return e
}

// existingCollector extracts the already-registered collector of type V from a
// prometheus.AlreadyRegisteredError.
func existingCollector[V prometheus.Collector](err error) (V, bool) {
	var zero V
	var are prometheus.AlreadyRegisteredError
	if !errors.As(err, &are) {
		return zero, false
	}
	existing, ok := are.ExistingCollector.(V)
	return existing, ok
}

func helpFor(name string) string {
	return "Temporal SDK metric " + name
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// prometheusMetricsHandler implements client.MetricsHandler backed by Prometheus.
type prometheusMetricsHandler struct {
	state *metricsState
	tags  map[string]string // sanitised label name → value
}

// WithTags returns a handler whose metrics carry the merged tags as labels.
func (h *prometheusMetricsHandler) WithTags(tags map[string]string) client.MetricsHandler {
	merged := make(map[string]string, len(h.tags)+len(tags))
	for k, v := range h.tags {
		merged[k] = v
	}
	for k, v := range tags {
		merged[sanitizeName(k)] = strings.ToValidUTF8(v, "�")
	}
	return &prometheusMetricsHandler{state: h.state, tags: merged}
}

// labelNames returns the sorted label names for the handler's current tags.
func (h *prometheusMetricsHandler) labelNames() []string {
	names := make([]string, 0, len(h.tags))
	for k := range h.tags {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// labelValues maps the handler's tags onto a metric's registered label names:
// missing labels become "", tags the metric was not registered with are dropped.
func (h *prometheusMetricsHandler) labelValues(registered []string) []string {
	values := make([]string, len(registered))
	for i, name := range registered {
		values[i] = h.tags[name]
	}
	return values
}

func (h *prometheusMetricsHandler) Counter(name string) client.MetricsCounter {
	e := getOrCreate(h.state, h.state.counters, sanitizeName(name), h.labelNames,
		func(n string, labels []string) *prometheus.CounterVec {
			return prometheus.NewCounterVec(prometheus.CounterOpts{Name: n, Help: helpFor(n)}, labels)
		})
	c, err := e.vec.GetMetricWithLabelValues(h.labelValues(e.labels)...)
	if err != nil {
		return nopMetric{}
	}
	return promCounter{c}
}

func (h *prometheusMetricsHandler) Gauge(name string) client.MetricsGauge {
	e := getOrCreate(h.state, h.state.gauges, sanitizeName(name), h.labelNames,
		func(n string, labels []string) *prometheus.GaugeVec {
			return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: n, Help: helpFor(n)}, labels)
		})
	g, err := e.vec.GetMetricWithLabelValues(h.labelValues(e.labels)...)
	if err != nil {
		return nopMetric{}
	}
	return promGauge{g}
}

func (h *prometheusMetricsHandler) Timer(name string) client.MetricsTimer {
	e := getOrCreate(h.state, h.state.histograms, sanitizeName(name), h.labelNames,
		func(n string, labels []string) *prometheus.HistogramVec {
			return prometheus.NewHistogramVec(prometheus.HistogramOpts{
				Name:    n,
				Help:    helpFor(n) + " (seconds)",
				Buckets: LatencyBuckets,
			}, labels)
		})
	o, err := e.vec.GetMetricWithLabelValues(h.labelValues(e.labels)...)
	if err != nil {
		return nopMetric{}
	}
	return promTimer{o}
}

// ---------------------------------------------------------------------------
// Metric adapters
// ---------------------------------------------------------------------------

// promCounter wraps prometheus.Counter to implement client.MetricsCounter.
type promCounter struct{ c prometheus.Counter }

// Inc adds delta. Prometheus counters panic on negative values, so those are
// ignored instead of crashing the worker.
func (p promCounter) Inc(delta int64) {
	if delta < 0 {
		return
	}
	p.c.Add(float64(delta))
}

// promGauge wraps prometheus.Gauge to implement client.MetricsGauge.
type promGauge struct{ g prometheus.Gauge }

func (p promGauge) Update(v float64) { p.g.Set(v) }

// promTimer wraps prometheus.Observer to implement client.MetricsTimer.
type promTimer struct{ o prometheus.Observer }

func (p promTimer) Record(d time.Duration) { p.o.Observe(d.Seconds()) }

// nopMetric is returned when a metric cannot be resolved; it never fails.
type nopMetric struct{}

func (nopMetric) Inc(int64)            {}
func (nopMetric) Update(float64)       {}
func (nopMetric) Record(time.Duration) {}

// sanitizeName maps an arbitrary string onto [a-zA-Z_][a-zA-Z0-9_]* and avoids
// the "__" prefix Prometheus reserves for internal use. Valid names are
// returned unchanged.
func sanitizeName(s string) string {
	if isValidName(s) {
		return s // fast path: SDK names and tag keys are already valid
	}
	if s == "" {
		return "_"
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range s {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.HasPrefix(out, "__") {
		out = out[1:]
	}
	return out
}

func isValidName(s string) bool {
	if s == "" || strings.HasPrefix(s, "__") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}
