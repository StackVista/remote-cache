// Package metrics owns the Prometheus registry and the counters/histograms
// the server emits. Keeping the registry private avoids accidental cross-app
// metric pollution from the default registry.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
)

type Metrics struct {
	registry *prometheus.Registry

	Requests        *prometheus.CounterVec
	RequestDuration *prometheus.HistogramVec

	hits        *prometheus.CounterVec
	misses      *prometheus.CounterVec
	writes      *prometheus.CounterVec
	bazelHits   *prometheus.CounterVec
	bazelMisses *prometheus.CounterVec
	bazelWrites *prometheus.CounterVec
}

func New() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_requests_total",
			Help: "Total HTTP requests handled, labelled by method, status, and role.",
		}, []string{"method", "status", "role"}),
		hits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_hits_total",
			Help: "Cache hits by level and requesting role.",
		}, []string{"level", "role"}),
		misses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_misses_total",
			Help: "Cache misses (no level had the entry) by requesting role.",
		}, []string{"role"}),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_writes_total",
			Help: "Cache writes by level, role, and result (ok/conflict/forbidden/error).",
		}, []string{"level", "role", "result"}),
		bazelHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_bazel_hits_total",
			Help: "Bazel HTTP cache hits by kind (ac/cas), level and requesting role.",
		}, []string{"kind", "level", "role"}),
		bazelMisses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_bazel_misses_total",
			Help: "Bazel HTTP cache misses by kind (ac/cas) and requesting role.",
		}, []string{"kind", "role"}),
		bazelWrites: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_bazel_writes_total",
			Help: "Bazel HTTP cache writes by kind, level, role and result (ok/exists/forbidden/full/unavailable/error/digest_mismatch/too_large/overloaded/timeout/bad_body).",
		}, []string{"kind", "level", "role", "result"}),
		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "cache_request_duration_seconds",
			Help:    "Request duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method"}),
	}
	reg.MustRegister(m.Requests, m.hits, m.misses, m.writes, m.bazelHits, m.bazelMisses, m.bazelWrites, m.RequestDuration)
	return m
}

func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Nx records into the cache_* families, keeping the result labels they had
// before the other outcomes existed.
func (m *Metrics) Nx() cache.Recorder { return nxRecorder{m} }

// Bazel records into the cache_bazel_* families under one kind (ac or cas).
func (m *Metrics) Bazel(kind string) cache.Recorder { return bazelRecorder{m, kind} }

type nxRecorder struct{ m *Metrics }

func (r nxRecorder) Hit(role auth.Role, level auth.Level) {
	r.m.hits.WithLabelValues(string(level), string(role)).Inc()
}

func (r nxRecorder) Miss(role auth.Role) { r.m.misses.WithLabelValues(string(role)).Inc() }

func (r nxRecorder) Write(role auth.Role, level auth.Level, o cache.Outcome) {
	var result string
	switch o {
	case cache.Stored, cache.Forbidden:
		result = string(o)
	case cache.Exists:
		result = "conflict"
	default:
		result = string(cache.Failed)
	}
	r.m.writes.WithLabelValues(string(level), string(role), result).Inc()
}

type bazelRecorder struct {
	m    *Metrics
	kind string
}

func (r bazelRecorder) Hit(role auth.Role, level auth.Level) {
	r.m.bazelHits.WithLabelValues(r.kind, string(level), string(role)).Inc()
}

func (r bazelRecorder) Miss(role auth.Role) {
	r.m.bazelMisses.WithLabelValues(r.kind, string(role)).Inc()
}

func (r bazelRecorder) Write(role auth.Role, level auth.Level, o cache.Outcome) {
	r.m.bazelWrites.WithLabelValues(r.kind, string(level), string(role), string(o)).Inc()
}
