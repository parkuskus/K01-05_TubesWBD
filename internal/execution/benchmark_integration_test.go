package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

const (
	// Matches maxBatchSize = 10_000 in internal/definition/validation.go.
	benchmarkMaxBatchSize = 10_000
	fullBenchmarkRows     = int64(1_000_000)
)

func TestPerfBenchmarkSQLDoesNotTargetSharedPublicTable(t *testing.T) {
	if got := benchmarkUpSQL("perf_fixture"); !strings.Contains(got, `"perf_fixture"."bench_orders"`) {
		t.Fatalf("scoped benchmark SQL is not scoped to its schema: %s", got)
	}
	if got := benchmarkFullUpSQL("perf_fixture"); !strings.Contains(got, `"perf_fixture"."bench_orders"`) || strings.Contains(strings.ToUpper(got), " WHERE ") {
		t.Fatalf("full-row benchmark SQL must target its schema without a partial WHERE clause: %s", got)
	}
}

func TestResolveBenchmarkTargetDSNPrioritizesDedicatedBenchmarkDatabase(t *testing.T) {
	t.Setenv("PLATFORM_DATABASE_URL", "postgres://user:pw@localhost:5432/platform")
	t.Setenv("PLATFORM_TEST_DATABASE_URL", "postgres://user:pw@localhost:5432/platform_test")
	t.Setenv("TEST_TARGET_DATABASE_URL", "postgres://target/test_target")
	t.Setenv("TARGET_TEST_DATABASE_URL", "postgres://target/target_test_a")
	t.Setenv("BENCHMARK_DATABASE_URL", "postgres://benchmark/target_test")
	t.Setenv("BENCHMARK_TARGET_DATABASE_URL", "postgres://benchmark/dedicated_bench")

	if got := resolveBenchmarkTargetDSN(); got != "postgres://benchmark/dedicated_bench" {
		t.Fatalf("resolveBenchmarkTargetDSN() = %q, want BENCHMARK_TARGET_DATABASE_URL", got)
	}
}

func TestResolveBenchmarkTargetDSNDoesNotFallbackToPlatformDB(t *testing.T) {
	t.Setenv("BENCHMARK_TARGET_DATABASE_URL", "")
	t.Setenv("BENCHMARK_DATABASE_URL", "")
	t.Setenv("TARGET_TEST_DATABASE_URL", "")
	t.Setenv("TEST_TARGET_DATABASE_URL", "")
	t.Setenv("PLATFORM_TEST_DATABASE_URL", "postgres://user:pw@localhost:5432/platform_test")
	t.Setenv("PLATFORM_DATABASE_URL", "postgres://user:pw@localhost:5432/platform")

	if got := resolveBenchmarkTargetDSN(); got != "" {
		t.Fatalf("resolveBenchmarkTargetDSN() leaked platform DSN %q", got)
	}
}

func TestParseProcSelfStatusMemoryAndSampleBenchmarkMemory(t *testing.T) {
	sampleStatus := "Name:\tworker\nState:\tR (running)\nVmPeak:\t 123456 kB\nVmSize:\t  98765 kB\nVmHWM:\t  45678 kB\nVmRSS:\t  32100 kB\n"
	rss, hwm := parseProcSelfStatusMemory(sampleStatus)
	if rss != 32100*1024 || hwm != 45678*1024 {
		t.Fatalf("parseProcSelfStatusMemory = (%d, %d), want (%d, %d)", rss, hwm, 32100*1024, 45678*1024)
	}

	snap := sampleBenchmarkMemory()
	if snap.HeapInuseBytes == 0 || snap.SysBytes == 0 {
		t.Fatalf("expected non-zero Go runtime heap/sys counters: %+v", snap)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		if snap.ProcessRSSBytes == 0 || snap.PeakRSSBytes == 0 {
			t.Fatalf("expected non-zero OS RSS counters on %s: %+v", runtime.GOOS, snap)
		}
	}
}

func newPerfBenchmarkSchema() (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return "perf_bench_" + hex.EncodeToString(suffix[:]), nil
}

func benchmarkTable(schema string) string {
	return pgx.Identifier{schema, "bench_orders"}.Sanitize()
}

func benchmarkFullUpSQL(schema string) string {
	return "UPDATE " + benchmarkTable(schema) + " SET status = 'RECONCILED_V2', amount_cents = amount_cents + 100, loyalty_tier = 'GOLD', updated_flag = TRUE;"
}

func benchmarkFullDownSQL(schema string) string {
	return "UPDATE " + benchmarkTable(schema) + " SET status = 'SETTLED', amount_cents = amount_cents - 100, loyalty_tier = 'STANDARD', updated_flag = FALSE;"
}

func benchmarkUpSQL(schema string) string {
	return "UPDATE " + benchmarkTable(schema) + " SET amount_cents = amount_cents + 100, loyalty_tier = 'GOLD', updated_flag = TRUE WHERE status = 'SETTLED';"
}

func benchmarkDownSQL(schema string) string {
	return "UPDATE " + benchmarkTable(schema) + " SET amount_cents = amount_cents - 100, loyalty_tier = 'STANDARD', updated_flag = FALSE WHERE status = 'SETTLED';"
}

// BenchmarkRunMetrics captures the timing, row counts, batch counts, Go heap,
// and OS-level process RSS metrics required by PERF-01.
type BenchmarkRunMetrics struct {
	Label                string
	TotalTableRows       int64
	AffectedRows         int64
	CommittedBatches     int
	BatchSize            int
	StatementDuration    time.Duration
	TotalCommitDuration  time.Duration
	AvgBatchDuration     time.Duration
	MaxBatchDuration     time.Duration
	PeakHeapAllocBytes   uint64
	PeakHeapInuseBytes   uint64
	TotalAllocDeltaBytes uint64
	PeakSysBytes         uint64
	PeakProcessRSSBytes  uint64
	PeakOSHWMBytes       uint64
	RSSSource            string
	FinalChecksumCents   int64
}

func resolveBenchmarkTargetDSN() string {
	for _, key := range []string{
		"BENCHMARK_TARGET_DATABASE_URL",
		"BENCHMARK_DATABASE_URL",
		"TARGET_TEST_DATABASE_URL",
		"TEST_TARGET_DATABASE_URL",
	} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

func resolveBenchmarkPlatformDSN(fallbackTargetDSN string) string {
	for _, key := range []string{
		"PLATFORM_TEST_DATABASE_URL",
		"TEST_PLATFORM_DATABASE_URL",
	} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return fallbackTargetDSN
}

func seedBenchmarkOrders(ctx context.Context, db *sql.DB, schema string, totalRows int64) error {
	table := benchmarkTable(schema)
	statusIndex := pgx.Identifier{"bench_orders_status_id_idx"}.Sanitize()
	tierIndex := pgx.Identifier{"bench_orders_loyalty_tier_idx"}.Sanitize()
	ddl := fmt.Sprintf(`
		DROP TABLE IF EXISTS %s;

		CREATE TABLE %s (
			id BIGINT PRIMARY KEY,
			customer_code TEXT NOT NULL,
			amount_cents BIGINT NOT NULL,
			status TEXT NOT NULL,
			loyalty_tier TEXT NOT NULL DEFAULT 'STANDARD',
			updated_flag BOOLEAN NOT NULL DEFAULT FALSE
		);`, table, table)
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("recreate bench_orders: %w", err)
	}

	insertSQL := fmt.Sprintf(`
		INSERT INTO %s (
			id,
			customer_code,
			amount_cents,
			status,
			loyalty_tier,
			updated_flag
		)
		SELECT
			gs AS id,
			'CUST-' || lpad(((gs %% 100000) + 1)::text, 6, '0') AS customer_code,
			((gs * 37) %% 500000) + 1000 AS amount_cents,
			CASE
				WHEN gs %% 10 = 0 THEN 'CANCELLED'
				ELSE 'SETTLED'
			END AS status,
			'STANDARD' AS loyalty_tier,
			FALSE AS updated_flag
		FROM generate_series(1, $1::bigint) AS gs
	`, table)
	if _, err := db.ExecContext(ctx, insertSQL, totalRows); err != nil {
		return fmt.Errorf("seed bench_orders (%d rows): %w", totalRows, err)
	}

	indexSQL := fmt.Sprintf(`
		CREATE INDEX %s
			ON %s (status, id);

		CREATE INDEX %s
			ON %s (loyalty_tier, customer_code);
	`, statusIndex, table, tierIndex, table)
	if _, err := db.ExecContext(ctx, indexSQL); err != nil {
		return fmt.Errorf("index bench_orders: %w", err)
	}

	if _, err := db.ExecContext(ctx, `VACUUM ANALYZE `+table); err != nil {
		return fmt.Errorf("vacuum analyze bench_orders: %w", err)
	}
	return nil
}

func queryBenchmarkFinalChecksum(ctx context.Context, db *sql.DB, schema string) (updatedRows int64, totalCents int64, err error) {
	q := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE updated_flag = TRUE AND loyalty_tier = 'GOLD'),
			COALESCE(SUM(amount_cents), 0)
		FROM %s
	`, benchmarkTable(schema))
	if err := db.QueryRowContext(ctx, q).Scan(&updatedRows, &totalCents); err != nil {
		return 0, 0, err
	}
	return updatedRows, totalCents, nil
}

type benchmarkMemorySampler struct {
	start     ProcessMemorySnapshot
	peakHeap  uint64
	peakInuse uint64
	peakSys   uint64
	peakRSS   uint64
	peakHWM   uint64
	lastTotal uint64
	rssSource string
}

func newBenchmarkMemorySampler() *benchmarkMemorySampler {
	runtime.GC()
	start := sampleBenchmarkMemory()
	return &benchmarkMemorySampler{
		start:     start,
		peakHeap:  start.HeapAllocBytes,
		peakInuse: start.HeapInuseBytes,
		peakSys:   start.SysBytes,
		peakRSS:   start.ProcessRSSBytes,
		peakHWM:   start.PeakRSSBytes,
		lastTotal: start.TotalAllocBytes,
		rssSource: start.RSSSource,
	}
}

func (s *benchmarkMemorySampler) Sample() {
	snap := sampleBenchmarkMemory()
	s.peakHeap = maxUint64(s.peakHeap, snap.HeapAllocBytes)
	s.peakInuse = maxUint64(s.peakInuse, snap.HeapInuseBytes)
	s.peakSys = maxUint64(s.peakSys, snap.SysBytes)
	s.peakRSS = maxUint64(s.peakRSS, snap.ProcessRSSBytes)
	s.peakHWM = maxUint64(s.peakHWM, snap.PeakRSSBytes)
	s.lastTotal = maxUint64(s.lastTotal, snap.TotalAllocBytes)
	if snap.RSSSource != "" {
		s.rssSource = snap.RSSSource
	}
}

func (s *benchmarkMemorySampler) TotalAllocDelta() uint64 {
	if s.lastTotal < s.start.TotalAllocBytes {
		return 0
	}
	return s.lastTotal - s.start.TotalAllocBytes
}

type benchmarkProgressObserver struct {
	inner     JobProgressUpdater
	sampler   *benchmarkMemorySampler
	lastTick  time.Time
	maxBatch  time.Duration
	batchCnt  int
}

func newBenchmarkProgressObserver(inner JobProgressUpdater, sampler *benchmarkMemorySampler) *benchmarkProgressObserver {
	return &benchmarkProgressObserver{
		inner:    inner,
		sampler:  sampler,
		lastTick: time.Now(),
	}
}

func (o *benchmarkProgressObserver) UpdateProgress(
	ctx context.Context,
	jobID contracts.JobID,
	leaseToken string,
	committedBatches int,
	committedRows int64,
	totalScopeRows int64,
	lastCursor string,
) error {
	now := time.Now()
	d := now.Sub(o.lastTick)
	o.lastTick = now
	if d > o.maxBatch {
		o.maxBatch = d
	}
	o.batchCnt++
	if o.sampler != nil {
		o.sampler.Sample()
	}
	if o.inner != nil {
		return o.inner.UpdateProgress(ctx, jobID, leaseToken, committedBatches, committedRows, totalScopeRows, lastCursor)
	}
	return nil
}

type benchmarkLiveRevalidator struct {
	platformDB *sql.DB
}

func (r *benchmarkLiveRevalidator) Revalidate(ctx context.Context, plan contracts.ExecutionPlan, _ contracts.ActiveHeadState) error {
	return r.checkLivePolicyAndConnection(ctx, plan)
}

func (r *benchmarkLiveRevalidator) RevalidateAtBatchBoundary(ctx context.Context, plan contracts.ExecutionPlan) error {
	return r.checkLivePolicyAndConnection(ctx, plan)
}

func (r *benchmarkLiveRevalidator) checkLivePolicyAndConnection(ctx context.Context, plan contracts.ExecutionPlan) error {
	var livePolicy, liveConnRev int64
	if err := r.platformDB.QueryRowContext(ctx, `SELECT version FROM platform_policy_version WHERE id=true`).Scan(&livePolicy); err != nil {
		return err
	}
	if livePolicy != plan.PolicyVersion {
		return contracts.ErrStalePolicyVersion
	}
	if err := r.platformDB.QueryRowContext(ctx, `SELECT revision FROM database_connections WHERE id=$1`, plan.TargetDatabaseID).Scan(&liveConnRev); err != nil {
		return err
	}
	if liveConnRev != plan.TargetConnectionRevision {
		return contracts.ErrStaleConnectionRevision
	}
	return nil
}

func runSingleUnbatchedBaseline(
	ctx context.Context,
	db *sql.DB,
	schema string,
	label string,
	totalRows int64,
	updateSQL string,
) (BenchmarkRunMetrics, error) {
	if err := seedBenchmarkOrders(ctx, db, schema, totalRows); err != nil {
		return BenchmarkRunMetrics{}, err
	}

	mem := newBenchmarkMemorySampler()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return BenchmarkRunMetrics{}, err
	}
	defer func() { _ = tx.Rollback() }()

	totalStart := time.Now()
	stmtStart := time.Now()
	res, err := tx.ExecContext(ctx, updateSQL)
	if err != nil {
		return BenchmarkRunMetrics{}, err
	}
	stmtDur := time.Since(stmtStart)

	affected, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return BenchmarkRunMetrics{}, err
	}
	totalDur := time.Since(totalStart)
	mem.Sample()

	_, checksumCents, err := queryBenchmarkFinalChecksum(ctx, db, schema)
	if err != nil {
		return BenchmarkRunMetrics{}, err
	}

	return BenchmarkRunMetrics{
		Label:                label,
		TotalTableRows:       totalRows,
		AffectedRows:         affected,
		CommittedBatches:     1,
		BatchSize:            int(affected),
		StatementDuration:    stmtDur,
		TotalCommitDuration:  totalDur,
		AvgBatchDuration:     totalDur,
		MaxBatchDuration:     totalDur,
		PeakHeapAllocBytes:   mem.peakHeap,
		PeakHeapInuseBytes:   mem.peakInuse,
		TotalAllocDeltaBytes: mem.TotalAllocDelta(),
		PeakSysBytes:         mem.peakSys,
		PeakProcessRSSBytes:  mem.peakRSS,
		PeakOSHWMBytes:       mem.peakHWM,
		RSSSource:            mem.rssSource,
		FinalChecksumCents:   checksumCents,
	}, nil
}

func logBenchmarkMetrics(t *testing.T, m BenchmarkRunMetrics) {
	t.Helper()
	const mb = 1024.0 * 1024.0
	t.Logf("[PERF-01] %s | rows=%d affected=%d | batches=%d batch_size=%d | total=%.2fms avg_batch=%.2fms max_batch=%.2fms | heap_inuse=%.2fMB total_alloc_delta=%.2fMB go_sys=%.2fMB proc_rss=%.2fMB peak_rss=%.2fMB (%s) | checksum=%d",
		m.Label,
		m.TotalTableRows,
		m.AffectedRows,
		m.CommittedBatches,
		m.BatchSize,
		float64(m.TotalCommitDuration)/float64(time.Millisecond),
		float64(m.AvgBatchDuration)/float64(time.Millisecond),
		float64(m.MaxBatchDuration)/float64(time.Millisecond),
		float64(m.PeakHeapInuseBytes)/mb,
		float64(m.TotalAllocDeltaBytes)/mb,
		float64(m.PeakSysBytes)/mb,
		float64(m.PeakProcessRSSBytes)/mb,
		float64(m.PeakOSHWMBytes)/mb,
		m.RSSSource,
		m.FinalChecksumCents,
	)
}

// TestBenchmarkRunnerDeterministicEquivalence verifies in-memory that running a
// migration across multiple keyset batches (including a mid-run PARTIAL halt at
// batch 3 followed by RESUME) produces 100% identical final row states and
// committed row counts as a single full run without duplicating any batch.
func TestBenchmarkRunnerDeterministicEquivalence(t *testing.T) {
	initialRows := map[int64]string{
		1:  "PENDING",
		2:  "PENDING",
		3:  "PENDING",
		4:  "PENDING",
		5:  "PENDING",
		6:  "PENDING",
		7:  "PENDING",
		8:  "PENDING",
		9:  "PENDING",
		10: "PENDING",
	}

	// 1. Clean full batch run (5 batches of 2 rows each = 10 rows).
	engineFull := newFakeBatchEngineDB(initialRows)
	sqlDBFull := sql.OpenDB(fakeBatchEngineConnector{db: engineFull})
	t.Cleanup(func() { _ = sqlDBFull.Close() })

	ctx := context.Background()
	connFull, err := sqlDBFull.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connFull.Close() }()

	execFull := NewBatchExecutor(newMemoryGateStore(), nil)
	planFull := sampleBatchPlan(contracts.DirectionApply)
	resFull, err := execFull.Execute(ctx, buildExecutionEnv(connFull, planFull, "job-full", "att-full"))
	if err != nil || resFull.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("full batch run failed: res=%+v err=%v", resFull, err)
	}
	if resFull.CommittedBatches != 5 || resFull.CommittedRows != 10 {
		t.Fatalf("full batch metrics = (%d batches, %d rows), want (5, 10)", resFull.CommittedBatches, resFull.CommittedRows)
	}

	// 2. Identical initial state with a deterministic failure on batch 3 (batches 1..2 committed -> PARTIAL),
	// followed by RESUME for batches 3..5.
	engineResume := newFakeBatchEngineDB(initialRows)
	engineResume.failOnBatchNo = 3
	engineResume.failBatchErr = errors.New("deterministic failpoint on batch 3")

	sqlDBResume := sql.OpenDB(fakeBatchEngineConnector{db: engineResume})
	t.Cleanup(func() { _ = sqlDBResume.Close() })

	connResume, err := sqlDBResume.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connResume.Close() }()

	gates := newMemoryGateStore()
	execResume := NewBatchExecutor(gates, nil)
	resPartial, err := execResume.Execute(ctx, buildExecutionEnv(connResume, planFull, "job-partial", "att-partial-1"))
	if err != nil || resPartial.JobStatus != contracts.JobStatusPartial {
		t.Fatalf("expected PARTIAL on batch 3 failpoint, got res=%+v err=%v", resPartial, err)
	}
	if resPartial.CommittedBatches != 2 || resPartial.CommittedRows != 4 {
		t.Fatalf("partial metrics = (%d batches, %d rows), want (2, 4)", resPartial.CommittedBatches, resPartial.CommittedRows)
	}

	planResume := sampleBatchPlan(contracts.DirectionResume)
	resResumed, err := execResume.Execute(ctx, buildExecutionEnv(connResume, planResume, "job-resume", "att-resume-1"))
	if err != nil || resResumed.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("expected SUCCESS on RESUME, got res=%+v err=%v", resResumed, err)
	}
	if resResumed.CommittedBatches != 5 || resResumed.CommittedRows != 10 {
		t.Fatalf("resumed metrics = (%d batches, %d rows), want (5, 10)", resResumed.CommittedBatches, resResumed.CommittedRows)
	}

	// Verify final table state of full run vs fail+resume run is 100% identical!
	for id := int64(1); id <= 10; id++ {
		if engineFull.tableRows[id] != engineResume.tableRows[id] {
			t.Fatalf("row %d mismatch between full run (%+v) and fail+resume run (%+v)",
				id, engineFull.tableRows[id], engineResume.tableRows[id])
		}
	}
}

// TestPerf01BatchVsSingleUpdateBenchmarkIntegration executes the live PostgreSQL
// PERF-01 benchmark suite:
//   - Validates BatchSize <= 10,000 (aligned with internal/definition validator cap).
//   - When RUN_PERF_BENCHMARK=1, calibrates full-row dataset >= 1,000,000 rows so single
//     full-row UPDATE + COMMIT exceeds 1 second without pg_sleep (100 batches x 10,000 rows).
//   - Runs 3x single unbatched full-row UPDATE baselines from identical initial states.
//   - Runs Mode Batch direct (BatchSize <= 10,000, 100% full-row) and End-to-End Worker
//     (PostgresJobStore + Approval/LiveRevalidation + Worker.ProcessOnce + BatchExecutor).
//   - Runs Mode Batch Halt @ Batch 4 (PARTIAL) + RESUME on full-row scope.
//   - Runs an additional Scoped Mode Batch (WHERE status = 'SETTLED') verification.
//   - Reports duration, HeapInuse, TotalAllocDelta, GoSys, and OS-level Process RSS / PeakRSS.
func TestPerf01BatchVsSingleUpdateBenchmarkIntegration(t *testing.T) {
	dsn := resolveBenchmarkTargetDSN()
	if dsn == "" {
		t.Skip("BENCHMARK_TARGET_DATABASE_URL / BENCHMARK_DATABASE_URL / TARGET_TEST_DATABASE_URL not set; skipping live Postgres benchmark")
	}
	if os.Getenv("RUN_PERF_BENCHMARK") == "" && testing.Short() {
		t.Skip("skipping dataset benchmark in -short mode")
	}

	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid benchmark test database configuration")
	}
	adminDB := stdlib.OpenDB(*config)
	var metadataSchemaExists bool
	if err := adminDB.QueryRowContext(context.Background(), `
		SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = 'if3110_platform')
	`).Scan(&metadataSchemaExists); err != nil {
		_ = adminDB.Close()
		t.Fatal("check benchmark metadata isolation")
	}
	if metadataSchemaExists {
		if strings.Contains(dsn, "target_test") || strings.Contains(dsn, "platform_test") {
			if _, err := adminDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS if3110_platform CASCADE"); err != nil {
				_ = adminDB.Close()
				t.Fatalf("reset benchmark metadata schema: %v", err)
			}
		} else {
			_ = adminDB.Close()
			t.Fatal("benchmark database already has if3110_platform metadata; refusing to touch existing metadata")
		}
	}
	schema, err := newPerfBenchmarkSchema()
	if err != nil {
		_ = adminDB.Close()
		t.Fatal("generate isolated benchmark schema")
	}
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := adminDB.ExecContext(context.Background(), "CREATE SCHEMA "+quotedSchema); err != nil {
		_ = adminDB.Close()
		t.Fatal("create isolated benchmark schema")
	}
	if _, err := adminDB.ExecContext(context.Background(), `CREATE SCHEMA if3110_platform`); err != nil {
		_, _ = adminDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE")
		_ = adminDB.Close()
		t.Fatal("create benchmark-owned metadata schema")
	}
	scopedConfig := config.Copy()
	if scopedConfig.RuntimeParams == nil {
		scopedConfig.RuntimeParams = make(map[string]string)
	}
	scopedConfig.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*scopedConfig)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.Close()
		if _, err := adminDB.ExecContext(cleanupCtx, "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE"); err != nil {
			t.Errorf("drop isolated benchmark schema: %v", err)
		}
		if _, err := adminDB.ExecContext(cleanupCtx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
			t.Errorf("drop benchmark-owned metadata schema: %v", err)
		}
		_ = adminDB.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	resetTargetMetadataSchema := func() {
		t.Helper()
		if _, err := adminDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE; CREATE SCHEMA if3110_platform;`); err != nil {
			t.Fatalf("reset target metadata schema: %v", err)
		}
	}

	// Default CI run exercises every scenario compactly (2,000 rows / 250 batch_size = 8 batches);
	// full benchmark run (RUN_PERF_BENCHMARK=1) calibrates >= 1,000,000 rows with BatchSize = 10,000 (validator max).
	totalRows := int64(2_000)
	batchSize := 250
	fullUpSQL := benchmarkFullUpSQL(schema)
	fullDownSQL := benchmarkFullDownSQL(schema)

	if os.Getenv("RUN_PERF_BENCHMARK") == "1" {
		totalRows = fullBenchmarkRows
		batchSize = benchmarkMaxBatchSize
		const minSingleUpdateDuration = 1050 * time.Millisecond
		for attempt := 0; attempt < 4; attempt++ {
			probe, err := runSingleUnbatchedBaseline(ctx, db, schema, "Calibration-Probe (Full-Row)", totalRows, fullUpSQL)
			if err != nil {
				t.Fatalf("calibration probe failed: %v", err)
			}
			if probe.TotalCommitDuration >= minSingleUpdateDuration || totalRows >= 8_000_000 {
				t.Logf("[PERF-01] calibrated full-row dataset: rows=%d affected=%d single_update_duration=%s batch_size=%d",
					totalRows, probe.AffectedRows, probe.TotalCommitDuration, batchSize)
				break
			}
			ratio := float64(1250*time.Millisecond) / float64(probe.TotalCommitDuration+1*time.Millisecond)
			if ratio < 1.5 {
				ratio = 1.5
			}
			totalRows = int64(float64(totalRows) * ratio)
		}
	}

	if batchSize > benchmarkMaxBatchSize {
		t.Fatalf("benchmark batch size %d exceeds validator maximum %d", batchSize, benchmarkMaxBatchSize)
	}
	expectedFullBatches := int((totalRows + int64(batchSize) - 1) / int64(batchSize))

	// 1. Run 3x Single Unbatched Full-Row UPDATE Baselines from identical initial states.
	var baselines [3]BenchmarkRunMetrics
	for i := 0; i < 3; i++ {
		m, err := runSingleUnbatchedBaseline(ctx, db, schema, fmt.Sprintf("Baseline-%d (Unbatched Full-Row)", i+1), totalRows, fullUpSQL)
		if err != nil {
			t.Fatalf("baseline %d failed: %v", i+1, err)
		}
		if m.AffectedRows != totalRows {
			t.Fatalf("baseline %d full-row affected = %d, want %d (100%% of table rows)", i+1, m.AffectedRows, totalRows)
		}
		baselines[i] = m
		logBenchmarkMetrics(t, m)
	}

	// 2. Run Mode Batch (Direct BatchExecutor, Full-Row, BatchSize <= 10,000) from identical initial state.
	resetTargetMetadataSchema()
	if err := seedBenchmarkOrders(ctx, db, schema, totalRows); err != nil {
		t.Fatalf("seed for direct batch run: %v", err)
	}

	connBatch, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn for direct batch run: %v", err)
	}

	memBatch := newBenchmarkMemorySampler()
	obsBatch := newBenchmarkProgressObserver(nil, memBatch)
	batchPlan := contracts.ExecutionPlan{
		RequestID:                "req-perf-full-batch-1",
		ExecutionID:              "exec-perf-full-batch-1",
		MigrationID:              "mig-perf-full-batch-1",
		RevisionID:               "rev-perf-full-batch-1",
		Version:                  1,
		Direction:                contracts.DirectionApply,
		Mode:                     contracts.ModeBatch,
		ActorID:                  "1",
		TargetDatabaseID:         "1",
		TargetConnectionRevision: 1,
		ExpectedActiveHead:       "",
		PolicyVersion:            1,
		UpSQL:                    fullUpSQL,
		DownSQL:                  fullDownSQL,
		Batch: contracts.BatchConfig{
			TableSchema:      schema,
			TableName:        "bench_orders",
			PrimaryKeyColumn: "id",
			ScopeWhere:       "",
			BatchSize:        batchSize,
		},
	}
	batchPlan.PlanChecksum = batchPlan.ComputeChecksum()

	batchExec := NewBatchExecutor(newMemoryGateStore(), obsBatch)
	obsBatch.lastTick = time.Now()
	batchStart := time.Now()
	resBatch, err := batchExec.Execute(ctx, buildExecutionEnv(connBatch, batchPlan, "job-perf-batch", "att-perf-batch"))
	batchDur := time.Since(batchStart)
	_ = connBatch.Close()
	memBatch.Sample()
	if err != nil || resBatch.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("direct batch run failed: res=%+v err=%v", resBatch, err)
	}
	if resBatch.CommittedBatches != expectedFullBatches || resBatch.CommittedRows != totalRows {
		t.Fatalf("direct batch metrics = (%d batches, %d rows), want (%d, %d)",
			resBatch.CommittedBatches, resBatch.CommittedRows, expectedFullBatches, totalRows)
	}

	batchUpdatedRows, batchChecksumCents, err := queryBenchmarkFinalChecksum(ctx, db, schema)
	if err != nil {
		t.Fatalf("checksum after direct batch run: %v", err)
	}
	if batchUpdatedRows != baselines[0].AffectedRows || batchChecksumCents != baselines[0].FinalChecksumCents {
		t.Fatalf("direct batch final state (%d rows, %d cents) != baseline (%d rows, %d cents)",
			batchUpdatedRows, batchChecksumCents, baselines[0].AffectedRows, baselines[0].FinalChecksumCents)
	}

	avgBatchDur := time.Duration(0)
	if resBatch.CommittedBatches > 0 {
		avgBatchDur = batchDur / time.Duration(resBatch.CommittedBatches)
	}
	logBenchmarkMetrics(t, BenchmarkRunMetrics{
		Label:                fmt.Sprintf("Mode Batch Direct (Full-Row, size=%d)", batchSize),
		TotalTableRows:       totalRows,
		AffectedRows:         resBatch.CommittedRows,
		CommittedBatches:     resBatch.CommittedBatches,
		BatchSize:            batchSize,
		StatementDuration:    batchDur,
		TotalCommitDuration:  batchDur,
		AvgBatchDuration:     avgBatchDur,
		MaxBatchDuration:     obsBatch.maxBatch,
		PeakHeapAllocBytes:   memBatch.peakHeap,
		PeakHeapInuseBytes:   memBatch.peakInuse,
		TotalAllocDeltaBytes: memBatch.TotalAllocDelta(),
		PeakSysBytes:         memBatch.peakSys,
		PeakProcessRSSBytes:  memBatch.peakRSS,
		PeakOSHWMBytes:       memBatch.peakHWM,
		RSSSource:            memBatch.rssSource,
		FinalChecksumCents:   batchChecksumCents,
	})

	// 3. Run End-to-End Worker Path (PostgresJobStore + Live Revalidation + Worker.ProcessOnce + BatchExecutor)
	// from identical initial state to measure real orchestration + checkpointing overhead.
	resetTargetMetadataSchema()
	if err := seedBenchmarkOrders(ctx, db, schema, totalRows); err != nil {
		t.Fatalf("seed for e2e worker run: %v", err)
	}

	platformDSN := resolveBenchmarkPlatformDSN(dsn)
	platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "perf_e2e_platform")
	jobStore := jobs.NewPostgresJobStore(platformDB)
	gates := NewPostgresGateStore(platformDB)

	e2ePlan := seedApprovedPlatformExecutionPlan(
		t,
		ctx,
		platformDB,
		"perf-e2e-target",
		1,
		contracts.ModeBatch,
		contracts.DirectionApply,
		fullUpSQL,
		fullDownSQL,
		"",
		contracts.BatchConfig{
			TableSchema:      schema,
			TableName:        "bench_orders",
			PrimaryKeyColumn: "id",
			ScopeWhere:       "",
			BatchSize:        batchSize,
		},
	)
	if _, err := jobStore.Publish(ctx, jobs.PublishInput{Plan: e2ePlan, IdempotencyKey: "idem-perf-e2e-1"}); err != nil {
		t.Fatalf("publish e2e benchmark job: %v", err)
	}

	memE2E := newBenchmarkMemorySampler()
	obsE2E := newBenchmarkProgressObserver(jobStore, memE2E)
	revalE2E := &benchmarkLiveRevalidator{platformDB: platformDB}
	e2eBatchExec := NewBatchExecutor(gates, obsE2E).WithBoundaryRevalidator(revalE2E)
	e2eModeExec := NewModeDispatchExecutor(NewOrdinaryExecutor(), e2eBatchExec)
	e2eRecoveryExec := NewRecoveryExecutor(e2eModeExec, gates)

	worker, err := NewWorker(WorkerConfig{
		WorkerID:          "worker-perf-e2e",
		Concurrency:       1,
		PollInterval:      50 * time.Millisecond,
		LeaseDuration:     60 * time.Second,
		HeartbeatInterval: 10 * time.Second,
		ExecutionTimeout:  15 * time.Minute,
		Queue:             jobStore,
		ConnProvider:      newRealTargetConnProvider(db),
		HeadReader:        TargetHeadReader{},
		Revalidator:       revalE2E,
		Executor:          e2eRecoveryExec,
	})
	if err != nil {
		t.Fatalf("new e2e benchmark worker: %v", err)
	}

	obsE2E.lastTick = time.Now()
	e2eStart := time.Now()
	processedE2E, err := worker.ProcessOnce(ctx, "worker-perf-e2e")
	e2eDur := time.Since(e2eStart)
	memE2E.Sample()
	if err != nil || !processedE2E {
		t.Fatalf("e2e worker.ProcessOnce failed: processed=%v err=%v", processedE2E, err)
	}

	var e2eJobStatus string
	var e2eBatches int
	var e2eRows int64
	if err := platformDB.QueryRowContext(
		ctx,
		`SELECT status, committed_batches, committed_rows FROM jobs WHERE request_id = $1`,
		string(e2ePlan.RequestID),
	).Scan(&e2eJobStatus, &e2eBatches, &e2eRows); err != nil {
		t.Fatalf("query e2e benchmark job: %v", err)
	}
	if e2eJobStatus != string(contracts.JobStatusSuccess) || e2eBatches != expectedFullBatches || e2eRows != totalRows {
		t.Fatalf("e2e job state = (%s, batches=%d, rows=%d), want (SUCCESS, batches=%d, rows=%d)",
			e2eJobStatus, e2eBatches, e2eRows, expectedFullBatches, totalRows)
	}

	e2eUpdatedRows, e2eChecksumCents, err := queryBenchmarkFinalChecksum(ctx, db, schema)
	if err != nil {
		t.Fatalf("checksum after e2e worker run: %v", err)
	}
	if e2eUpdatedRows != baselines[0].AffectedRows || e2eChecksumCents != baselines[0].FinalChecksumCents {
		t.Fatalf("e2e worker final state (%d rows, %d cents) != baseline (%d rows, %d cents)",
			e2eUpdatedRows, e2eChecksumCents, baselines[0].AffectedRows, baselines[0].FinalChecksumCents)
	}

	avgE2EDur := time.Duration(0)
	if e2eBatches > 0 {
		avgE2EDur = e2eDur / time.Duration(e2eBatches)
	}
	logBenchmarkMetrics(t, BenchmarkRunMetrics{
		Label:                fmt.Sprintf("E2E Worker.ProcessOnce (Full-Row, size=%d)", batchSize),
		TotalTableRows:       totalRows,
		AffectedRows:         e2eRows,
		CommittedBatches:     e2eBatches,
		BatchSize:            batchSize,
		StatementDuration:    e2eDur,
		TotalCommitDuration:  e2eDur,
		AvgBatchDuration:     avgE2EDur,
		MaxBatchDuration:     obsE2E.maxBatch,
		PeakHeapAllocBytes:   memE2E.peakHeap,
		PeakHeapInuseBytes:   memE2E.peakInuse,
		TotalAllocDeltaBytes: memE2E.TotalAllocDelta(),
		PeakSysBytes:         memE2E.peakSys,
		PeakProcessRSSBytes:  memE2E.peakRSS,
		PeakOSHWMBytes:       memE2E.peakHWM,
		RSSSource:            memE2E.rssSource,
		FinalChecksumCents:   e2eChecksumCents,
	})

	// 4. Run Full-Row Batch Halt at Batch 5 (PARTIAL after 4 batches) + RESUME to completion.
	resetTargetMetadataSchema()
	if err := seedBenchmarkOrders(ctx, db, schema, totalRows); err != nil {
		t.Fatalf("seed for fail+resume run: %v", err)
	}
	connResume, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn for halt+resume run: %v", err)
	}

	memResume := newBenchmarkMemorySampler()
	obsResume := newBenchmarkProgressObserver(nil, memResume)
	haltGates := newMemoryGateStore()
	pauseExec := NewBatchExecutor(haltGates, obsResume).WithPauseChecker(func(_ context.Context, _ contracts.JobID, nextBatchNo int) bool {
		return nextBatchNo == 5
	})
	partialPlan := batchPlan
	partialPlan.ExecutionID = "exec-perf-full-halt"
	partialPlan.MigrationID = "mig-perf-full-halt"
	partialPlan.Version = 2
	partialPlan.ExpectedActiveHead = ""
	partialPlan.PlanChecksum = partialPlan.ComputeChecksum()

	obsResume.lastTick = time.Now()
	haltStart := time.Now()
	resHalt, err := pauseExec.Execute(ctx, buildExecutionEnv(connResume, partialPlan, "job-perf-halt", "att-perf-halt"))
	haltDur := time.Since(haltStart)
	memResume.Sample()
	if err != nil || resHalt.JobStatus != contracts.JobStatusPartial || resHalt.CommittedBatches != 4 {
		_ = connResume.Close()
		t.Fatalf("expected PARTIAL after 4 committed batches, got res=%+v err=%v", resHalt, err)
	}

	resumePlan := partialPlan
	resumePlan.Direction = contracts.DirectionResume
	resumePlan.OriginExecutionID = partialPlan.ExecutionID
	resumePlan.ExecutionID = "exec-perf-full-resume"
	resumePlan.PlanChecksum = resumePlan.ComputeChecksum()

	resumeExec := NewBatchExecutor(haltGates, obsResume)
	obsResume.lastTick = time.Now()
	resumeStart := time.Now()
	resResume, err := resumeExec.Execute(ctx, buildExecutionEnv(connResume, resumePlan, "job-perf-resume", "att-perf-resume"))
	resumeDur := time.Since(resumeStart)
	_ = connResume.Close()
	memResume.Sample()
	if err != nil || resResume.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("expected SUCCESS on RESUME, got res=%+v err=%v", resResume, err)
	}
	if resResume.CommittedBatches != expectedFullBatches || resResume.CommittedRows != totalRows {
		t.Fatalf("halt+resume totals = (%d batches, %d rows), want (%d, %d)",
			resResume.CommittedBatches, resResume.CommittedRows, expectedFullBatches, totalRows)
	}

	resumedUpdatedRows, resumedChecksumCents, err := queryBenchmarkFinalChecksum(ctx, db, schema)
	if err != nil {
		t.Fatalf("checksum after fail+resume run: %v", err)
	}
	if resumedUpdatedRows != baselines[0].AffectedRows || resumedChecksumCents != baselines[0].FinalChecksumCents {
		t.Fatalf("fail+resume final state (%d rows, %d cents) != baseline (%d rows, %d cents)",
			resumedUpdatedRows, resumedChecksumCents, baselines[0].AffectedRows, baselines[0].FinalChecksumCents)
	}

	totalHaltResumeDur := haltDur + resumeDur
	avgResumeDur := time.Duration(0)
	if resResume.CommittedBatches > 0 {
		avgResumeDur = totalHaltResumeDur / time.Duration(resResume.CommittedBatches)
	}
	logBenchmarkMetrics(t, BenchmarkRunMetrics{
		Label:                fmt.Sprintf("Mode Batch Halt@4 + Resume (Full-Row, size=%d)", batchSize),
		TotalTableRows:       totalRows,
		AffectedRows:         resResume.CommittedRows,
		CommittedBatches:     resResume.CommittedBatches,
		BatchSize:            batchSize,
		StatementDuration:    totalHaltResumeDur,
		TotalCommitDuration:  totalHaltResumeDur,
		AvgBatchDuration:     avgResumeDur,
		MaxBatchDuration:     obsResume.maxBatch,
		PeakHeapAllocBytes:   memResume.peakHeap,
		PeakHeapInuseBytes:   memResume.peakInuse,
		TotalAllocDeltaBytes: memResume.TotalAllocDelta(),
		PeakSysBytes:         memResume.peakSys,
		PeakProcessRSSBytes:  memResume.peakRSS,
		PeakOSHWMBytes:       memResume.peakHWM,
		RSSSource:            memResume.rssSource,
		FinalChecksumCents:   resumedChecksumCents,
	})

	// 5. Additional verification: Scoped Mode Batch (WHERE status = 'SETTLED', 90% rows)
	// preserves CANCELLED rows untouched while matching a scoped single baseline.
	resetTargetMetadataSchema()
	if err := seedBenchmarkOrders(ctx, db, schema, totalRows); err != nil {
		t.Fatalf("seed for scoped batch run: %v", err)
	}
	connScoped, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn for scoped batch run: %v", err)
	}
	expectedSettledRows := totalRows - (totalRows / 10)
	memScoped := newBenchmarkMemorySampler()
	obsScoped := newBenchmarkProgressObserver(nil, memScoped)
	scopedPlan := contracts.ExecutionPlan{
		RequestID:                "req-perf-scoped-batch",
		ExecutionID:              "exec-perf-scoped-batch",
		MigrationID:              "mig-perf-scoped-batch",
		RevisionID:               "rev-perf-scoped-batch",
		Version:                  1,
		Direction:                contracts.DirectionApply,
		Mode:                     contracts.ModeBatch,
		ActorID:                  "1",
		TargetDatabaseID:         "1",
		TargetConnectionRevision: 1,
		ExpectedActiveHead:       "",
		PolicyVersion:            1,
		UpSQL:                    benchmarkUpSQL(schema),
		DownSQL:                  benchmarkDownSQL(schema),
		Batch: contracts.BatchConfig{
			TableSchema:      schema,
			TableName:        "bench_orders",
			PrimaryKeyColumn: "id",
			ScopeWhere:       "status = 'SETTLED'",
			BatchSize:        batchSize,
		},
	}
	scopedPlan.PlanChecksum = scopedPlan.ComputeChecksum()

	obsScoped.lastTick = time.Now()
	scopedStart := time.Now()
	resScoped, err := NewBatchExecutor(newMemoryGateStore(), obsScoped).Execute(
		ctx, buildExecutionEnv(connScoped, scopedPlan, "job-perf-scoped", "att-perf-scoped"),
	)
	scopedDur := time.Since(scopedStart)
	_ = connScoped.Close()
	memScoped.Sample()
	if err != nil || resScoped.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("scoped batch run failed: res=%+v err=%v", resScoped, err)
	}
	if resScoped.CommittedRows != expectedSettledRows {
		t.Fatalf("scoped committed rows = %d, want %d", resScoped.CommittedRows, expectedSettledRows)
	}
	scopedUpdatedRows, scopedChecksumCents, err := queryBenchmarkFinalChecksum(ctx, db, schema)
	if err != nil || scopedUpdatedRows != expectedSettledRows {
		t.Fatalf("scoped updated rows = %d (err=%v), want %d", scopedUpdatedRows, err, expectedSettledRows)
	}
	avgScopedDur := time.Duration(0)
	if resScoped.CommittedBatches > 0 {
		avgScopedDur = scopedDur / time.Duration(resScoped.CommittedBatches)
	}
	logBenchmarkMetrics(t, BenchmarkRunMetrics{
		Label:                fmt.Sprintf("Mode Batch Scoped (WHERE status='SETTLED', size=%d)", batchSize),
		TotalTableRows:       totalRows,
		AffectedRows:         resScoped.CommittedRows,
		CommittedBatches:     resScoped.CommittedBatches,
		BatchSize:            batchSize,
		StatementDuration:    scopedDur,
		TotalCommitDuration:  scopedDur,
		AvgBatchDuration:     avgScopedDur,
		MaxBatchDuration:     obsScoped.maxBatch,
		PeakHeapAllocBytes:   memScoped.peakHeap,
		PeakHeapInuseBytes:   memScoped.peakInuse,
		TotalAllocDeltaBytes: memScoped.TotalAllocDelta(),
		PeakSysBytes:         memScoped.peakSys,
		PeakProcessRSSBytes:  memScoped.peakRSS,
		PeakOSHWMBytes:       memScoped.peakHWM,
		RSSSource:            memScoped.rssSource,
		FinalChecksumCents:   scopedChecksumCents,
	})
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}
