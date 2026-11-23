package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Each API/worker process owns its registry. No user/database/job/query IDs are
// metric labels. Instrumentation is a no-op until the local listener is enabled.
type Metrics struct {
	registry        *prometheus.Registry
	queueWait       *prometheus.HistogramVec
	lockWait        *prometheus.HistogramVec
	attemptDuration *prometheus.HistogramVec
	retries         *prometheus.CounterVec
	batches         *prometheus.CounterVec
	rows            *prometheus.CounterVec
	httpDuration    *prometheus.HistogramVec
}

var activeMetrics atomic.Pointer[Metrics]

func newMetrics(service string, db *sql.DB, targetStats func() []sql.DBStats) *Metrics {
	m := &Metrics{registry: prometheus.NewRegistry()}
	reg := prometheus.WrapRegistererWith(prometheus.Labels{"service": service}, m.registry)
	hist := func(name, help string, labels ...string) *prometheus.HistogramVec {
		v := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "teras_" + name, Help: help,
			Buckets: []float64{.001, .01, .05, .1, .5, 1, 5, 15, 30, 60, 300, 900}}, labels)
		reg.MustRegister(v)
		return v
	}
	m.queueWait = hist("queue_wait_seconds", "Time eligible in queue before a claim, including lock retry backoff only after it expires.", "direction")
	m.lockWait = hist("lock_acquire_seconds", "Duration of each nonblocking target lock acquisition attempt, not time holding the lock.", "result")
	m.attemptDuration = hist("attempt_duration_seconds", "Worker attempt duration by persisted outcome; retries are separate attempts.", "direction", "status")
	m.httpDuration = hist("http_request_duration_seconds", "API HTTP duration without URL or identity labels.", "method", "status_class")
	m.retries = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "teras_retries_total", Help: "Retries scheduled by this process."}, []string{"direction"})
	m.batches = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "teras_batches_committed_total", Help: "Batch transactions acknowledged committed by this process, including compensation."}, []string{"direction"})
	m.rows = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "teras_rows_committed_total", Help: "Rows in acknowledged committed batches; compensation counts as additional processed work."}, []string{"direction"})
	reg.MustRegister(m.retries, m.batches, m.rows, collectors.NewDBStatsCollector(db, "platform"),
		&queueCollector{db: db, targetStats: targetStats})
	return m
}

// StartMetrics serves only a dedicated loopback port, never the browser/API
// router or its reverse proxy. Empty configuration preserves existing behavior.
func StartMetrics(service string, db *sql.DB, targetStats func() []sql.DBStats) (func(context.Context) error, error) {
	address := strings.TrimSpace(os.Getenv("OBSERVABILITY_METRICS_ADDR"))
	if address == "" {
		return func(context.Context) error { return nil }, nil
	}
	host, port, err := net.SplitHostPort(address)
	n, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || n < 1 || n > 65535 || (host != "127.0.0.1" && host != "::1") {
		return nil, errors.New("OBSERVABILITY_METRICS_ADDR must be a numeric loopback address and valid port")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, errors.New("listen on local metrics port")
	}
	m := newMetrics(service, db, targetStats)
	mux := http.NewServeMux()
	handler := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Timeout: 2 * time.Second, MaxRequestsInFlight: 2})
	mux.Handle("GET /metrics", handler)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 15 * time.Second}
	activeMetrics.Store(m)
	go func() { _ = server.Serve(listener) }()
	return func(ctx context.Context) error {
		activeMetrics.CompareAndSwap(m, nil)
		err := server.Shutdown(ctx)
		if err != nil {
			_ = server.Close()
		}
		return err
	}, nil
}

func metricDirection(value string) string {
	switch value {
	case "APPLY", "ROLLBACK", "FORWARD", "RESUME", "COMPENSATE":
		return value
	}
	return "OTHER"
}
func metricStatus(value string) string {
	switch value {
	case "PENDING", "RUNNING", "RETRY_WAIT", "BLOCKED", "PARTIAL", "PARTIALLY_REVERTED", "UNKNOWN", "SUCCESS", "FAILED":
		return value
	}
	return "OTHER"
}
func ObserveQueueWait(direction string, available time.Time) {
	if m := activeMetrics.Load(); m != nil && !available.IsZero() {
		m.queueWait.WithLabelValues(metricDirection(direction)).Observe(max(0, time.Since(available).Seconds()))
	}
}
func ObserveLock(elapsed time.Duration, err error, busy bool) {
	if m := activeMetrics.Load(); m != nil {
		result := "SUCCESS"
		if err != nil {
			result = "FAILED"
		}
		if busy {
			result = "BUSY"
		}
		m.lockWait.WithLabelValues(result).Observe(elapsed.Seconds())
	}
}
func ObserveAttempt(direction, status string, started time.Time, retry bool) {
	if m := activeMetrics.Load(); m != nil {
		if !started.IsZero() {
			m.attemptDuration.WithLabelValues(metricDirection(direction), metricStatus(status)).Observe(max(0, time.Since(started).Seconds()))
		}
		if retry {
			m.retries.WithLabelValues(metricDirection(direction)).Inc()
		}
	}
}
func ObserveBatch(direction string, rows int64, committed bool) {
	if m := activeMetrics.Load(); m != nil && committed {
		m.batches.WithLabelValues(metricDirection(direction)).Inc()
		m.rows.WithLabelValues(metricDirection(direction)).Add(float64(max(0, rows)))
	}
}
func ObserveHTTP(method string, status int, elapsed time.Duration) {
	if m := activeMetrics.Load(); m != nil {
		switch method {
		case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		default:
			method = "OTHER"
		}
		class := "OTHER"
		if status >= 100 && status < 600 {
			class = strconv.Itoa(status/100) + "xx"
		}
		m.httpDuration.WithLabelValues(method, class).Observe(elapsed.Seconds())
	}
}

var jobsDesc = prometheus.NewDesc("teras_jobs", "Retained durable jobs by current status; not attempt history or number of successful HTTP 202 responses.", []string{"status"}, nil)
var queueSuccessDesc = prometheus.NewDesc("teras_queue_scrape_success", "Whether the bounded read-only queue query succeeded.", nil, nil)
var poolOpenDesc = prometheus.NewDesc("teras_target_pool_connections", "Connections in cached target viewer pools, aggregated without target identity.", []string{"state"}, nil)
var poolWaitDesc = prometheus.NewDesc("teras_target_pool_wait_seconds", "Cumulative acquisition wait in currently cached target viewer pools; resets on pool eviction.", nil, nil)

type queueCollector struct {
	db          *sql.DB
	targetStats func() []sql.DBStats
}

func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- jobsDesc
	ch <- queueSuccessDesc
	ch <- poolOpenDesc
	ch <- poolWaitDesc
}
func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rows, err := c.db.QueryContext(ctx, `SELECT status,count(*) FROM jobs GROUP BY status`)
	counts := map[string]float64{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var status string
			var count float64
			if err = rows.Scan(&status, &count); err != nil {
				break
			}
			counts[metricStatus(status)] += count
		}
		if err == nil {
			err = rows.Err()
		}
	}
	success := 0.
	if err == nil {
		success = 1
		for _, status := range []string{"PENDING", "RUNNING", "RETRY_WAIT", "BLOCKED", "PARTIAL", "PARTIALLY_REVERTED", "UNKNOWN", "SUCCESS", "FAILED"} {
			ch <- prometheus.MustNewConstMetric(jobsDesc, prometheus.GaugeValue, counts[status], status)
		}
	}
	ch <- prometheus.MustNewConstMetric(queueSuccessDesc, prometheus.GaugeValue, success)
	if c.targetStats != nil {
		stats := c.targetStats()
		if len(stats) > 0 {
			var inUse, idle int
			var wait time.Duration
			for _, s := range stats {
				inUse += s.InUse
				idle += s.Idle
				wait += s.WaitDuration
			}
			ch <- prometheus.MustNewConstMetric(poolOpenDesc, prometheus.GaugeValue, float64(inUse), "active")
			ch <- prometheus.MustNewConstMetric(poolOpenDesc, prometheus.GaugeValue, float64(idle), "idle")
			ch <- prometheus.MustNewConstMetric(poolWaitDesc, prometheus.GaugeValue, wait.Seconds())
		}
	}
}
