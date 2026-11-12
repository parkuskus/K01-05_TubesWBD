param(
    [string]$TargetDsn = "",
    [int64]$Rows = 1000000
)

$ErrorActionPreference = "Stop"

function Resolve-BenchmarkDsn([string]$Explicit) {
    if (-not [string]::IsNullOrWhiteSpace($Explicit)) {
        return $Explicit.Trim()
    }
    foreach ($name in @("BENCHMARK_TARGET_DATABASE_URL", "BENCHMARK_DATABASE_URL", "TARGET_TEST_DATABASE_URL")) {
        $val = [Environment]::GetEnvironmentVariable($name)
        if (-not [string]::IsNullOrWhiteSpace($val)) {
            return $val.Trim()
        }
    }
    return ""
}

$ResolvedDsn = Resolve-BenchmarkDsn $TargetDsn
if ([string]::IsNullOrWhiteSpace($ResolvedDsn)) {
    throw "Set -TargetDsn or BENCHMARK_TARGET_DATABASE_URL (or BENCHMARK_DATABASE_URL / TARGET_TEST_DATABASE_URL) to a disposable benchmark target PostgreSQL URL."
}

# seedbench owns disposable-target validation and DSN parsing/redaction.
$PreviousTarget = $env:BENCHMARK_TARGET_DATABASE_URL
$PreviousDatabase = $env:BENCHMARK_DATABASE_URL
$PreviousPerf = $env:RUN_PERF_BENCHMARK
try {
    $env:BENCHMARK_TARGET_DATABASE_URL = $ResolvedDsn
    Write-Host "==> [1/2] Calibrating deterministic full-row benchmark dataset (>1s single UPDATE)"
    & go run ./cmd/seedbench -rows $Rows -mode calibrate
    if ($LASTEXITCODE -ne 0) {
        throw "Benchmark calibration failed (exit $LASTEXITCODE)."
    }

    Write-Host "==> [2/2] Running PERF-01 Single UPDATE vs Mode Batch (<=10k) & Worker benchmark"
    $env:BENCHMARK_DATABASE_URL = $ResolvedDsn
    $env:RUN_PERF_BENCHMARK = "1"
    & go test -v -count=1 -timeout 25m -run TestPerf01BatchVsSingleUpdateBenchmarkIntegration ./internal/execution/...
    if ($LASTEXITCODE -ne 0) {
        throw "Benchmark tests failed (exit $LASTEXITCODE)."
    }
} finally {
    $env:BENCHMARK_TARGET_DATABASE_URL = $PreviousTarget
    $env:BENCHMARK_DATABASE_URL = $PreviousDatabase
    $env:RUN_PERF_BENCHMARK = $PreviousPerf
}
