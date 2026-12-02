// Package telemetry owns a private registry and deliberately finite label sets.
package telemetry

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Metrics struct {
	registry   *prometheus.Registry
	counters   map[string]*prometheus.CounterVec
	gauges     map[string]*prometheus.GaugeVec
	histograms map[string]*prometheus.HistogramVec
	ready      atomic.Bool
	live       atomic.Bool
}

func New() *Metrics {
	m := &Metrics{registry: prometheus.NewRegistry(), counters: map[string]*prometheus.CounterVec{}, gauges: map[string]*prometheus.GaugeVec{}}
	for _, name := range strings.Fields("received_total processed_total output_written_total output_dropped_total cel_evaluations_total event_cache_evictions_total watch_reconnects_total gaps_total oversize_total writer_errors_total diagnostic_dropped_total internal_dropped_total projection_errors_total cache_misses_total input_oversize_total event_cache_oversize_total") {
		v := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kube_state_logger_" + name, Help: name}, []string{"flow", "reason"})
		m.counters[name] = v
		m.registry.MustRegister(v)
	}
	for _, name := range strings.Fields("leader collecting stream_available baseline_ready last_received_timestamp_seconds last_processed_timestamp_seconds queue_records queue_bytes event_cache_entries event_cache_bytes draining drain_duration_seconds baseline_bytes") {
		v := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kube_state_logger_" + name, Help: name}, []string{"flow", "stage"})
		m.gauges[name] = v
		m.registry.MustRegister(v)
	}
	m.histograms = map[string]*prometheus.HistogramVec{}
	for _, name := range []string{"processing_duration_seconds", "output_latency_seconds"} {
		h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kube_state_logger_" + name, Help: name, Buckets: []float64{.0001, .0005, .001, .005, .01, .05, .1, .5, 1, 5, 30}}, []string{"flow"})
		m.histograms[name] = h
		m.registry.MustRegister(h)
	}
	m.registry.MustRegister(prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	m.live.Store(true)
	return m
}
func flowLabel(s string) string {
	switch s {
	case "node", "event", "internal", "stderr", "":
		return s
	}
	return "other"
}
func reasonLabel(s string) string {
	switch s {
	case "", "queue_full", "closed", "write_error", "encode_error", "oversize", "rate_limited", "pending_full", "accept", "reject", "error", "startup", "takeover", "expired", "forbidden", "unauthorized", "eof", "timeout", "watch_error", "list_error", "cache_miss", "count_reset", "evicted", "budget", "projection_error", "invalid_count", "baseline_limit", "shutdown", "input", "output", "stderr", "baseline", "processing", "list_failed", "disconnect", "baseline_budget":
		return s
	}
	return "other"
}
func (m *Metrics) Count(name, flow, reason string) {
	if m != nil {
		if v := m.counters[name]; v != nil {
			v.WithLabelValues(flowLabel(flow), reasonLabel(reason)).Inc()
		}
	}
}
func (m *Metrics) Set(name, flow, stage string, value float64) {
	if m != nil {
		if v := m.gauges[name]; v != nil {
			v.WithLabelValues(flowLabel(flow), reasonLabel(stage)).Set(value)
		}
	}
}
func (m *Metrics) Observe(name, flow string, seconds float64) {
	if m != nil {
		if h := m.histograms[name]; h != nil {
			h.WithLabelValues(flowLabel(flow)).Observe(seconds)
		}
	}
}
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
func (m *Metrics) SetReady(v bool) { m.ready.Store(v) }
func (m *Metrics) SetLive(v bool)  { m.live.Store(v) }
func health(v *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !v.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
}
func (m *Metrics) ReadyHandler() http.Handler { return health(&m.ready) }
func (m *Metrics) LiveHandler() http.Handler  { return health(&m.live) }
func (m *Metrics) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", m.Handler())
	mux.Handle("/readyz", m.ReadyHandler())
	mux.Handle("/livez", m.LiveHandler())
	return mux
}
