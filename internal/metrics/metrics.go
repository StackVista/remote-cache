// Package metrics owns the Prometheus registry and the counters/histograms
// the server emits. Keeping the registry private avoids accidental cross-app
// metric pollution from the default registry.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Metrics struct {
	registry *prometheus.Registry

	Requests        *prometheus.CounterVec
	Hits            *prometheus.CounterVec
	Misses          *prometheus.CounterVec
	Writes          *prometheus.CounterVec
	RequestDuration *prometheus.HistogramVec
}

func New() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_requests_total",
			Help: "Total HTTP requests handled, labelled by method, status, and role.",
		}, []string{"method", "status", "role"}),
		Hits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_hits_total",
			Help: "Cache hits by level and requesting role.",
		}, []string{"level", "role"}),
		Misses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_misses_total",
			Help: "Cache misses (no level had the entry) by requesting role.",
		}, []string{"role"}),
		Writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_writes_total",
			Help: "Cache writes by level, role, and result (ok/conflict/forbidden/error).",
		}, []string{"level", "role", "result"}),
		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "cache_request_duration_seconds",
			Help:    "Request duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method"}),
	}
	reg.MustRegister(m.Requests, m.Hits, m.Misses, m.Writes, m.RequestDuration)
	return m
}

func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
