package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	logsproto "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	tracesproto "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestOTLPExportPreservesRedactionAndTraceCorrelation(t *testing.T) {
	var mu sync.Mutex
	var exportedLogs logsproto.ExportLogsServiceRequest
	var exportedTraces tracesproto.ExportTraceServiceRequest
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer gz.Close()
			reader = gz
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
		}
		if bytes.Contains(data, []byte("private-")) {
			t.Error("secret leaked through OTLP")
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/logs":
			err = proto.Unmarshal(data, &exportedLogs)
		case "/v1/traces":
			err = proto.Unmarshal(data, &exportedTraces)
		default:
			t.Errorf("unexpected exporter path %s", r.URL.Path)
		}
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	t.Setenv("OBSERVABILITY_OTLP_ENDPOINT", collector.URL)
	previousProvider, previousLogger, previousPropagator, previousErrors := otel.GetTracerProvider(), slog.Default(), otel.GetTextMapPropagator(), otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		slog.SetDefault(previousLogger)
		otel.SetTextMapPropagator(previousPropagator)
		otel.SetErrorHandler(previousErrors)
	})
	var console, traces bytes.Buffer
	shutdown, err := Setup("teras-data-test", &console, &traces)
	if err != nil {
		t.Fatal(err)
	}
	ctx, span := StartSpan(context.Background(), "observability.correlated")
	slog.Default().With("password", "private-password").InfoContext(ctx, "observability.test", "query", "SELECT 'private-query'", "cookie", "private-cookie")
	slog.InfoContext(ctx, "migration.audit", "migration_sql_snapshot", MigrationSQLSnapshot("UPDATE audit_fixture SET value=1"))
	longSQL := "SELECT '" + strings.Repeat("synthetic", 4096) + "'"
	slog.InfoContext(ctx, "migration.audit.large", "migration_sql_snapshot", MigrationSQLSnapshot(longSQL))
	span.End()
	if err = shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(exportedLogs.ResourceLogs) != 1 || len(exportedTraces.ResourceSpans) != 1 {
		t.Fatal("both signals must reach collector")
	}
	record := exportedLogs.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	traceRecord := exportedTraces.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if !bytes.Equal(record.TraceId, traceRecord.TraceId) || !bytes.Equal(record.SpanId, traceRecord.SpanId) {
		t.Fatal("log/trace correlation lost")
	}
	if strings.Contains(console.String(), "private-") || !strings.Contains(console.String(), "observability.test") || traces.Len() != 0 {
		t.Fatal("console redaction/default OTLP selection incorrect")
	}
	if !strings.Contains(console.String(), "UPDATE audit_fixture SET value=1") {
		t.Fatal("explicit immutable SQL audit field was lost")
	}
	if !strings.Contains(console.String(), longSQL) {
		t.Fatal("remote limits truncated the mandatory console audit")
	}
	for _, entry := range exportedLogs.ResourceLogs[0].ScopeLogs[0].LogRecords {
		for _, attr := range entry.Attributes {
			if attr.Key == "migration_sql_snapshot" && len(attr.Value.GetStringValue()) > 16*1024 {
				t.Fatal("unbounded remote SQL attribute")
			}
		}
	}
}

func TestCollectorOutageDoesNotBlockApplicationLogging(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer collector.Close()
	t.Setenv("OBSERVABILITY_OTLP_ENDPOINT", collector.URL)
	previousProvider, previousLogger, previousPropagator, previousErrors := otel.GetTracerProvider(), slog.Default(), otel.GetTextMapPropagator(), otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		slog.SetDefault(previousLogger)
		otel.SetTextMapPropagator(previousPropagator)
		otel.SetErrorHandler(previousErrors)
	})
	var console, traces bytes.Buffer
	shutdown, err := Setup("teras-data-test", &console, &traces)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	for i := 0; i < 50; i++ {
		slog.Info("application.continues", "status", "SUCCESS")
	}
	if time.Since(started) > time.Second {
		t.Fatal("logging synchronously waited for unavailable collector")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = shutdown(ctx)
	if strings.Count(console.String(), "application.continues") != 50 || strings.Count(console.String(), "telemetry.export_failed") > 5 {
		t.Fatal("console logs lost or exporter diagnostic loop detected")
	}
}

func TestObservabilityConfigRefusesRemoteEndpoints(t *testing.T) {
	for _, endpoint := range []string{"https://example.com", "http://0.0.0.0:4318", "http://localhost@evil.test", "http://127.0.0.1:4318/private", "http://127.0.0.1:4318?token=secret"} {
		if localEndpoint(endpoint) {
			t.Errorf("accepted %s", endpoint)
		}
	}
	for _, address := range []string{"0.0.0.0:9464", ":9464", "localhost:9464", "127.0.0.1:0", "127.0.0.1:99999"} {
		t.Setenv("OBSERVABILITY_METRICS_ADDR", address)
		if _, err := StartMetrics("test", nil, nil); err == nil {
			t.Errorf("accepted unsafe metrics address %s", address)
		}
	}
	t.Setenv("OBSERVABILITY_METRICS_ADDR", "")
	stop, err := StartMetrics("test", nil, nil)
	if err != nil || stop(context.Background()) != nil {
		t.Fatal("disabled metrics should not require a database or listener")
	}
}

func TestPostgresMetricsExposeBoundedLabelsAndRealQueue(t *testing.T) {
	dsn := os.Getenv("TELEMETRY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TELEMETRY_TEST_DATABASE_URL not set")
	}
	db, err := OpenPlatform(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TEMP TABLE jobs(status text); INSERT INTO jobs VALUES('FAILED'),('FAILED'),('SUCCESS')`); err != nil {
		t.Fatal(err)
	}
	m := newMetrics("teras-data-test", db, func() []sql.DBStats { return []sql.DBStats{{InUse: 2, Idle: 3, WaitDuration: time.Second}} })
	previous := activeMetrics.Swap(m)
	defer activeMetrics.Store(previous)
	ObserveQueueWait("private-direction", time.Now().Add(-time.Second))
	ObserveAttempt("APPLY", "SUCCESS", time.Now().Add(-time.Second), false)
	ObserveAttempt("APPLY", "RETRY_WAIT", time.Now(), true)
	ObserveBatch("APPLY", 10, true)
	ObserveBatch("APPLY", 99, false)
	ObserveLock(time.Millisecond, nil, false)
	ObserveHTTP("private-method", 200, time.Millisecond)
	w := httptest.NewRecorder()
	promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()
	for _, want := range []string{`teras_jobs{service="teras-data-test",status="FAILED"} 2`, `teras_rows_committed_total{direction="APPLY",service="teras-data-test"} 10`, `teras_retries_total{direction="APPLY",service="teras-data-test"} 1`, `go_sql_in_use_connections`, `teras_target_pool_connections{service="teras-data-test",state="active"} 2`, `direction="OTHER"`, `method="OTHER"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing metric %s", want)
		}
	}
	for _, forbidden := range []string{"private-", "job_id=", "database_id=", "user_id=", "query=", "actor_id="} {
		if strings.Contains(body, forbidden) {
			t.Errorf("unbounded/private metric label %s", forbidden)
		}
	}
	if w.Code != 200 {
		t.Fatal(w.Code, body)
	}
	_ = db.Close()
	w = httptest.NewRecorder()
	promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(w.Body.String(), `teras_queue_scrape_success{service="teras-data-test"} 0`) || strings.Contains(w.Body.String(), `teras_jobs{`) {
		t.Fatal("database failure must be explicit, not reported as an empty healthy queue")
	}
}
