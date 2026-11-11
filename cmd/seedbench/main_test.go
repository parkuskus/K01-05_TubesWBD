package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestResolveDSNRejectsPlatformFallbacks(t *testing.T) {
	env := map[string]string{
		"PLATFORM_DATABASE_URL":      "postgres://user:secret@localhost:5432/platform?sslmode=disable",
		"PLATFORM_TEST_DATABASE_URL": "postgres://user:secret@localhost:5432/platform_test?sslmode=disable",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}

	if got := resolveDSNWithLookup("", lookup); got != "" {
		t.Fatalf("resolveDSNWithLookup unexpectedly fell back to platform env URL: %q", got)
	}

	env["TARGET_DATABASE_URL"] = "postgres://app:pw@localhost:5432/target_a?sslmode=disable"
	env["TARGET_TEST_DATABASE_URL"] = "postgres://app:pw@localhost:5432/target_test_a?sslmode=disable"
	env["BENCHMARK_DATABASE_URL"] = "postgres://app:pw@localhost:5432/bench_db?sslmode=disable"
	env["BENCHMARK_TARGET_DATABASE_URL"] = "postgres://app:pw@localhost:5432/bench_target?sslmode=disable"

	if got := resolveDSNWithLookup("", lookup); got != env["BENCHMARK_TARGET_DATABASE_URL"] {
		t.Fatalf("resolveDSNWithLookup prioritized %q, want BENCHMARK_TARGET_DATABASE_URL", got)
	}
	if got := resolveDSNWithLookup("postgres://cli:pw@localhost:5432/custom_bench", lookup); got != "postgres://cli:pw@localhost:5432/custom_bench" {
		t.Fatalf("explicit flag DSN was not prioritized: %q", got)
	}
}

func TestValidateTargetDSNRejectsPlatformAndSystemDatabases(t *testing.T) {
	for _, rejected := range []string{
		"",
		"not a valid ::: dsn",
		"postgres://user:secret@localhost:5432/platform?sslmode=disable",
		"postgres://user:secret@localhost:5432/platform_test?sslmode=disable",
		"postgres://user:secret@localhost:5432/postgres?sslmode=disable",
		"postgres://user:secret@localhost:5432/?sslmode=disable",
	} {
		err := validateTargetDSN(rejected)
		if err == nil {
			t.Fatalf("validateTargetDSN(%q) unexpectedly succeeded", rejected)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("validateTargetDSN(%q) leaked secret in error: %v", rejected, err)
		}
	}

	for _, allowed := range []string{
		"postgres://platform_app:secret@localhost:5432/target_test_a?sslmode=disable",
		"postgres://bench:pw@localhost:5432/bench_target?sslmode=disable",
	} {
		if err := validateTargetDSN(allowed); err != nil {
			t.Fatalf("validateTargetDSN(%q) unexpected error: %v", allowed, err)
		}
	}
}

func TestValidateBenchmarkSchemaForbidsSharedOrInternalSchemas(t *testing.T) {
	for _, bad := range []string{"", "public", "if3110_platform", "pg_catalog", "information_schema", "pg_temp_1", "bad-schema"} {
		if _, err := validateBenchmarkSchema(bad); err == nil {
			t.Fatalf("validateBenchmarkSchema(%q) unexpectedly succeeded", bad)
		}
	}
	if got, err := validateBenchmarkSchema(defaultBenchmarkSchema); err != nil || got != defaultBenchmarkSchema {
		t.Fatalf("validateBenchmarkSchema(%q) = %q, %v", defaultBenchmarkSchema, got, err)
	}
	if sqlText := benchmarkFullUpdateSQL("perf_benchmark"); strings.Contains(strings.ToUpper(sqlText), " WHERE ") {
		t.Fatalf("full-row update SQL must not contain a partial WHERE filter: %s", sqlText)
	}
}

func TestRunRedactsCredentialsFromLogsAndErrors(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))

	secretDSN := "postgres://bench_user:top_secret_pass@127.0.0.1:1/platform_test?sslmode=disable"
	err := run(logger, secretDSN, defaultBenchmarkSchema, 1000, "seed", time.Second)
	if err == nil {
		t.Fatal("expected run against platform_test to fail")
	}

	combined := buf.String() + "\n" + err.Error()
	if strings.Contains(combined, "top_secret_pass") {
		t.Fatalf("seedbench leaked password in output/error: %s", combined)
	}
}
