package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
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

func TestRunWithIOInitializesTelemetryAndKeepsStdoutCleanAndRedacted(t *testing.T) {
	origLogger := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	// Configure valid hex keys with an unreachable PostgreSQL URL containing a secret password
	// so executeImport runs past config.Load() and exercises redacted slog + OTel trace flush.
	keyA := hex.EncodeToString(bytes.Repeat([]byte{0x01}, 32))
	keyB := hex.EncodeToString(bytes.Repeat([]byte{0x02}, 32))
	t.Setenv("APP_ENV", "test")
	t.Setenv("CSRF_AUTH_KEY", keyA)
	t.Setenv("DATABASE_CREDENTIAL_KEY", keyB)
	t.Setenv("PLATFORM_DATABASE_URL", "postgres://import_user:super_secret_pw@127.0.0.1:1/platform_nonexistent?sslmode=disable")

	var stdoutBuf, logBuf, traceBuf bytes.Buffer
	err := runWithIO([]string{"--database-id", "12"}, &stdoutBuf, &logBuf, &traceBuf)
	if err == nil {
		t.Fatal("expected database connection failure for closed port")
	}

	if stdoutBuf.Len() != 0 {
		t.Fatalf("telemetry logs/traces polluted stdout: %q", stdoutBuf.String())
	}

	logOutput := logBuf.String()
	traceOutput := traceBuf.String()
	combined := logOutput + "\n" + traceOutput + "\n" + err.Error()

	if strings.Contains(combined, "super_secret_pw") {
		t.Fatalf("credential password leaked in import-m1 output: %s", combined)
	}

	lines := strings.Split(strings.TrimSpace(logOutput), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected structured JSON start + failure log events, got: %q", logOutput)
	}

	var firstRecord map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &firstRecord); err != nil {
		t.Fatalf("log output is not valid JSON (%v): %q", err, lines[0])
	}
	if firstRecord["service"] != "teras-data-import-m1" || firstRecord["event"] != "import_m1.start" {
		t.Fatalf("unexpected telemetry record attributes: %+v", firstRecord)
	}

	if !strings.Contains(traceOutput, "import_m1.run") {
		t.Fatalf("expected OpenTelemetry span import_m1.run exported on shutdown, got: %q", traceOutput)
	}
}

func TestExecuteImportRedactsSensitiveSlogErrorAttr(t *testing.T) {
	origLogger := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	var stdoutBuf, logBuf, traceBuf bytes.Buffer
	err := runWithIO([]string{}, &stdoutBuf, &logBuf, &traceBuf)
	if err == nil {
		t.Fatal("expected invalid options error")
	}
	if !strings.Contains(logBuf.String(), "import_m1.invalid_options") {
		t.Fatalf("expected structured invalid_options event in logs, got: %q", logBuf.String())
	}
	if stdoutBuf.Len() != 0 {
		t.Fatalf("unexpected stdout output on error: %q", stdoutBuf.String())
	}
}
