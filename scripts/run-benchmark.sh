#!/usr/bin/env bash
set -euo pipefail

ROWS="${1:-${BENCHMARK_ROWS:-1000000}}"
TARGET_DSN="${BENCHMARK_TARGET_DATABASE_URL:-${BENCHMARK_DATABASE_URL:-${TARGET_TEST_DATABASE_URL:-}}}"

if [ -z "${TARGET_DSN}" ]; then
  echo "ERROR: Set BENCHMARK_TARGET_DATABASE_URL (or BENCHMARK_DATABASE_URL / TARGET_TEST_DATABASE_URL) to a disposable benchmark target PostgreSQL URL." >&2
  exit 1
fi

# seedbench validates the disposable target and owns DSN parsing/redaction.
# Pass credentials through the environment, never argv or wrapper output.
echo "==> [1/2] Calibrating deterministic full-row benchmark dataset (>1s single UPDATE)"
BENCHMARK_TARGET_DATABASE_URL="${TARGET_DSN}" \
  go run ./cmd/seedbench -rows "${ROWS}" -mode calibrate

echo "==> [2/2] Running PERF-01 Single UPDATE vs Mode Batch (<=10k) & Worker benchmark"
BENCHMARK_TARGET_DATABASE_URL="${TARGET_DSN}" BENCHMARK_DATABASE_URL="${TARGET_DSN}" RUN_PERF_BENCHMARK=1 \
  go test -v -count=1 -timeout 25m -run TestPerf01BatchVsSingleUpdateBenchmarkIntegration ./internal/execution/...
