package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
)

func TestParseOptionsDefaultsToDryRun(t *testing.T) {
	opts, err := parseOptions([]string{"--database-id", "12"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.databaseID != "12" || opts.apply {
		t.Fatalf("parseOptions() = %+v, want database 12 and dry-run", opts)
	}
}

func TestParseOptionsRequiresTargetAndAdminForApply(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--database-id", "12", "--apply"},
		{"--database-id", "0"},
		{"--database-id", "01"},
		{"--database-id", "postgres://user:secret@host/db"},
		{"--database-id", "12", "--actor-id", "invalid"},
	} {
		if _, err := parseOptions(args); err == nil {
			t.Fatalf("parseOptions(%v) succeeded, want usage error", args)
		}
	}
	opts, err := parseOptions([]string{"--database-id", "12", "--actor-id", "7", "--apply"})
	if err != nil || !opts.apply || opts.actorID != "7" {
		t.Fatalf("parseOptions(apply) = %+v, %v", opts, err)
	}
}

func preserveTelemetry(t *testing.T) {
	t.Helper()
	logger, provider, propagator, handler := slog.Default(), otel.GetTracerProvider(), otel.GetTextMapPropagator(), otel.GetErrorHandler()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
		otel.SetErrorHandler(handler)
	})
}

type diagnosticBuffer struct {
	bytes.Buffer
	mu sync.Mutex
}

func (b *diagnosticBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(data)
}

func decodeDiagnostics(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	var records []map[string]any
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err == io.EOF {
			return records
		} else if err != nil {
			t.Fatalf("diagnostics are not JSON: %v", err)
		}
		records = append(records, record)
	}
}

func assertImportTelemetry(t *testing.T, data []byte, status, mode string) {
	t.Helper()
	var result, span map[string]any
	for _, record := range decodeDiagnostics(t, data) {
		if record["event"] == "legacy.import.result" {
			if result != nil {
				t.Fatal("duplicate import result")
			}
			result = record
		}
		if record["Name"] == "legacy.import" {
			span = record
		}
	}
	if result == nil || span == nil || result["status"] != status || result["mode"] != mode || result["service"] != "teras-data-import-m1" {
		t.Fatalf("missing result or flushed span: result=%v span=%v", result, span)
	}
	sc := span["SpanContext"].(map[string]any)
	if result["trace_id"] != sc["TraceID"] || result["span_id"] != sc["SpanID"] || result["request_id"] == "" {
		t.Fatal("lifecycle log and flushed span are not correlated")
	}
	spanStatus := span["Status"].(map[string]any)["Code"]
	if status == "FAILED" && spanStatus != "Error" || status == "SUCCESS" && spanStatus == "Error" {
		t.Fatalf("span status=%v for %s", spanStatus, status)
	}
}

func TestRunFlushesFailedSpanAndRedactsInvalidArguments(t *testing.T) {
	preserveTelemetry(t)
	var out bytes.Buffer
	var diagnostics diagnosticBuffer
	err := run([]string{"--apply=postgres://user:secret-fixture@host/db"}, &out, &diagnostics)
	if err == nil || out.Len() != 0 || strings.Contains(diagnostics.String(), "secret-fixture") {
		t.Fatalf("invalid arguments: err=%v stdout=%q", err, out.String())
	}
	assertImportTelemetry(t, diagnostics.Bytes(), "FAILED", "UNKNOWN")
}

func TestRunLogsConfigurationFailureWithoutSecrets(t *testing.T) {
	preserveTelemetry(t)
	t.Chdir(t.TempDir())
	t.Setenv("APP_ENV", "test")
	t.Setenv("PLATFORM_DATABASE_URL", "")
	var out bytes.Buffer
	var diagnostics diagnosticBuffer
	if err := run([]string{"--database-id", "12"}, &out, &diagnostics); err == nil || out.Len() != 0 {
		t.Fatalf("configuration failure: err=%v stdout=%q", err, out.String())
	}
	assertImportTelemetry(t, diagnostics.Bytes(), "FAILED", "DRY-RUN")
}
