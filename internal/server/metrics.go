package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics are the server's Prometheus metrics.
type Metrics struct {
	registry          *prometheus.Registry
	requests          *prometheus.CounterVec
	duration          *prometheus.HistogramVec
	messagesPosted    prometheus.Counter
	messagesDeleted   prometheus.Counter
	streams           prometheus.Gauge
	eventsSent        prometheus.Counter
	retentionDeleted  prometheus.Counter
	partitionsDropped prometheus.Counter
	tasksClosed       *prometheus.CounterVec
	maintenance       *prometheus.CounterVec
}

// NewMetrics registers the metrics on a new registry.
func NewMetrics() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_http_requests_total", Help: "HTTP requests by route and status code.",
		}, []string{"route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "barcamp_http_request_duration_seconds", Help: "HTTP request duration by route, without event streams.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route"}),
		messagesPosted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_messages_posted_total", Help: "Messages posted.",
		}),
		messagesDeleted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_messages_deleted_total", Help: "Messages deleted by their owners or administrators.",
		}),
		streams: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "barcamp_event_streams", Help: "Open event streams on this replica.",
		}),
		eventsSent: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_events_sent_total", Help: "Events written to event streams on this replica.",
		}),
		retentionDeleted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_retention_deleted_messages_total", Help: "Messages deleted because they expired.",
		}),
		partitionsDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_partitions_dropped_total", Help: "Message partitions dropped after their rows expired.",
		}),
		tasksClosed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_task_rooms_closed_total", Help: "Task rooms closed, by reason.",
		}, []string{"reason"}),
		maintenance: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_maintenance_runs_total", Help: "Maintenance runs by result (ok, error, skipped).",
		}, []string{"result"}),
	}
	m.registry.MustRegister(m.requests, m.duration, m.messagesPosted, m.messagesDeleted, m.streams,
		m.eventsSent, m.retentionDeleted, m.partitionsDropped, m.tasksClosed, m.maintenance,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// Handler serves the metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the flusher.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// instrument counts requests by the route pattern that served them.
func (m *Metrics) instrument(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		h(rec, r)
		route := r.Pattern
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		m.requests.WithLabelValues(route, strconv.Itoa(rec.status)).Inc()
		if route != "GET /api/v1/events" {
			m.duration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		}
	})
}
