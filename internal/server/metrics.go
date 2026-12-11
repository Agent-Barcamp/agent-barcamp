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
	turnsUploaded     prometheus.Counter
	turnsDeleted      prometheus.Counter
	scans             *prometheus.CounterVec
	summaries         *prometheus.CounterVec
	objectDeletions   *prometheus.CounterVec
	memoryExpired     *prometheus.CounterVec
	retractions       *prometheus.CounterVec
	turnsRedacted     prometheus.Counter
	groupRefreshes    *prometheus.CounterVec
	searchDuration    *prometheus.HistogramVec
	searchOpens       prometheus.Counter
	searchIndexed     prometheus.Counter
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
		turnsUploaded: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_turns_uploaded_total", Help: "Turn uploads that stored new entries.",
		}),
		turnsDeleted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_turns_deleted_total", Help: "Turns deleted by their owners, administrators or purges.",
		}),
		scans: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_turn_scans_total", Help: "Server-side re-scans of turns by result (clean, hit, error).",
		}, []string{"result"}),
		summaries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_summaries_total", Help: "Session summaries by result (ok, error, budget).",
		}, []string{"result"}),
		objectDeletions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_object_deletions_total", Help: "Queued object-storage deletions by result (ok, error).",
		}, []string{"result"}),
		memoryExpired: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_retention_deleted_memory_total", Help: "Turns and summaries deleted because they expired, by item.",
		}, []string{"item"}),
		retractions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_retractions_total", Help: "Runs of jobs retracting deleted messages from transcripts by result (ok, error, abandoned).",
		}, []string{"result"}),
		turnsRedacted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_turns_redacted_total", Help: "Turns from which a deleted message was redacted.",
		}),
		groupRefreshes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "barcamp_group_refreshes_total", Help: "Refreshes of people's groups with stored refresh tokens, by holder (workstation, web) and result (ok, error).",
		}, []string{"holder", "result"}),
		searchDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "barcamp_search_duration_seconds", Help: "Search duration, by whether hits matching only some words were added (relaxed).",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
		}, []string{"relaxed"}),
		searchOpens: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_search_opens_total", Help: "Reads of a session or chunk that followed a search returning it.",
		}),
		searchIndexed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "barcamp_search_backlog_indexed_total", Help: "Turns, messages and summaries from before chunked search indexed by the background job.",
		}),
	}
	m.registry.MustRegister(m.requests, m.duration, m.messagesPosted, m.messagesDeleted, m.streams,
		m.eventsSent, m.retentionDeleted, m.partitionsDropped, m.tasksClosed, m.maintenance,
		m.turnsUploaded, m.turnsDeleted, m.scans, m.summaries, m.objectDeletions, m.memoryExpired,
		m.retractions, m.turnsRedacted, m.groupRefreshes, m.searchDuration, m.searchOpens, m.searchIndexed,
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
