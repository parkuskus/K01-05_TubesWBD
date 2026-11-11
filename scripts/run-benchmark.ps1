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

function Redact-PostgresDsn([string]$Dsn) {
    if ([string]::IsNullOrWhiteSpace($Dsn)) {
        return ""
    }
    $masked = $Dsn -replace '://([^:/@\s]+):([^@/\s]+)@', '://$1:REDACTED@'
    $masked = $masked -replace '(?i)(password=)([^\s&;]+)', '$1REDACTED'
    return $masked
}

$ResolvedDsn = Resolve-BenchmarkDsn $TargetDsn
if ([string]::IsNullOrWhiteSpace($ResolvedDsn)) {
    throw "Set -TargetDsn or BENCHMARK_TARGET_DATABASE_URL (or BENCHMARK_DATABASE_URL / TARGET_TEST_DATABASE_URL) to a disposable benchmark target PostgreSQL URL."
}

try {
    $uri = [System.Uri]$ResolvedDsn
    $dbName = $uri.AbsolutePath.TrimStart('/').ToLowerInvariant()
    if ($dbName -in @("", "platform", "platform_test", "postgres", "template0", "template1")) {
        throw "Refusing protected/platform database '$dbName' for benchmark execution."
    }
} catch [System.UriFormatException] {
    # Key-value DSN checked server-side by seedbench
}

$RedactedDsn = Redact-PostgresDsn $ResolvedDsn

Write-Host "==> [1/2] Calibrating deterministic full-row benchmark dataset (>1s single UPDATE) on $RedactedDsn"
go run ./cmd/seedbench -dsn "$ResolvedDsn" -rows $Rows -mode calibrate

Write-Host "==> [2/2] Running PERF-01 Single UPDATE vs Mode Batch (<=10k) & E2E Worker benchmark on $RedactedDsn"
$env:BENCHMARK_TARGET_DATABASE_URL = $ResolvedDsn
$env:BENCHMARK_DATABASE_URL = $ResolvedDsn
$env:RUN_PERF_BENCHMARK = "1"
go test -v -count=1 -timeout 25m -run TestPerf01BatchVsSingleUpdateBenchmarkIntegration ./internal/execution/...
