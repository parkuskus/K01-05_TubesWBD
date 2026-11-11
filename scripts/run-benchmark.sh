#!/usr/bin/env bash
set -euo pipefail

ROWS="${1:-${BENCHMARK_ROWS:-1000000}}"
TARGET_DSN="${BENCHMARK_TARGET_DATABASE_URL:-${BENCHMARK_DATABASE_URL:-${TARGET_TEST_DATABASE_URL:-}}}"

if [ -z "${TARGET_DSN}" ]; then
  echo "ERROR: Set BENCHMARK_TARGET_DATABASE_URL (or BENCHMARK_DATABASE_URL / TARGET_TEST_DATABASE_URL) to a disposable benchmark target PostgreSQL URL." >&2
  echo "Example: BENCHMARK_TARGET_DATABASE_URL='postgres://platform_app:platform_dev_password@localhost:5432/target_test_a?sslmode=disable' ./scripts/run-benchmark.sh 1000000" >&2
  exit 1
fi

redact_postgres_url() {
  printf '%s' "$1" | sed -E 's#(://[^:/@]+):[^@/]+@#\1:REDACTED@#g; s#(^|[?&; ])password=[^&; ]+#\1password=REDACTED#Ig'
}

db_name="$(printf '%s' "${TARGET_DSN}" | sed -E 's#^[^:]+://([^/@]+@)?[^/]+/([^?]+).*$#\2#' | tr '[:upper:]' '[:lower:]')"
case "${db_name}" in
  ""|"platform"|"platform_test"|"postgres"|"template0"|"template1")
    echo "ERROR: Refusing protected/platform database '${db_name}' for benchmark execution." >&2
    exit 1
    ;;
esac

REDACTED_DSN="$(redact_postgres_url "${TARGET_DSN}")"

echo "==> [1/2] Calibrating deterministic full-row benchmark dataset (>1s single UPDATE) on ${REDACTED_DSN}"
go run ./cmd/seedbench -dsn "${TARGET_DSN}" -rows "${ROWS}" -mode calibrate

echo "==> [2/2] Running PERF-01 Single UPDATE vs Mode Batch (<=10k) & E2E Worker benchmark on ${REDACTED_DSN}"
BENCHMARK_TARGET_DATABASE_URL="${TARGET_DSN}" BENCHMARK_DATABASE_URL="${TARGET_DSN}" RUN_PERF_BENCHMARK=1 \
  go test -v -count=1 -timeout 25m -run TestPerf01BatchVsSingleUpdateBenchmarkIntegration ./internal/execution/...
