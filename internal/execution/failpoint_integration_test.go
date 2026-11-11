package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

// TestFailpointAfterBatchDataUpdateBeforeCheckpointRollsBackBatchAtomically
// verifies that if a failure occurs AFTER the batch UPDATE has modified target
// rows inside the batch transaction (specifically while writing batch_checkpoints),
// the entire batch transaction rolls back atomically so no rows from the failed
// batch remain modified while earlier committed batches stay intact (PARTIAL).
func TestFailpointAfterBatchDataUpdateBeforeCheckpointRollsBackBatchAtomically(t *testing.T) {
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
	})
	// Fail on batch 2 specifically during UPDATE batch_checkpoints (after rows 30, 40 were updated in tx).
	engine.failOnCheckpointBatchNo = 2

	sqlDB := sql.OpenDB(fakeBatchEngineConnector{db: engine})
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	gates := newMemoryGateStore()
	batchExec := NewBatchExecutor(gates, nil)

	plan := sampleBatchPlan(contracts.DirectionApply)
	res, err := batchExec.Execute(ctx, buildExecutionEnv(conn, plan, "job-fp-ckpt", "att-fp-ckpt"))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.JobStatus != contracts.JobStatusPartial {
		t.Fatalf("JobStatus = %s, want PARTIAL", res.JobStatus)
	}
	if res.CommittedBatches != 1 || res.CommittedRows != 2 || res.LastCommittedCursor != "20" {
		t.Fatalf("result counters = %+v, want CommittedBatches=1 CommittedRows=2 LastCommittedCursor=20", res)
	}

	// Batch 1 (rows 10, 20) must remain committed ("MIGRATED").
	for _, id := range []int64{10, 20} {
		if engine.tableRows[id].Status != "MIGRATED" {
			t.Fatalf("batch 1 row %d status = %q, want MIGRATED", id, engine.tableRows[id].Status)
		}
	}
	// Batch 2 (rows 30, 40) had its data updated before the checkpoint failure,
	// so the transaction rollback MUST have restored them to "PENDING"!
	for _, id := range []int64{30, 40} {
		if engine.tableRows[id].Status != "PENDING" {
			t.Fatalf("batch 2 row %d status = %q, want PENDING (must roll back together with failed checkpoint)",
				id, engine.tableRows[id].Status)
		}
	}
}

// TestFailpointWorkerCrashAfterTargetCommitBeforeQueueUpdateReconcilesWithoutReexecution
// simulates a worker crashing immediately after tx.Commit() succeeds on the target
// database (leaving a durable commit proof in if3110_platform.execution_commits)
// before the platform jobs table could be updated. When the replacement worker
// claims the job and runs RecoveryExecutor, it reconciles the job to SUCCESS
// without re-executing the migration SQL.
func TestFailpointWorkerCrashAfterTargetCommitBeforeQueueUpdateReconcilesWithoutReexecution(t *testing.T) {
	targetDB := newFakeOrdinaryTargetDB()
	sqlDB := sql.OpenDB(fakeOrdinaryConnector{db: targetDB})
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx := context.Background()
	conn1, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	plan := contracts.ExecutionPlan{
		RequestID:                "req-crash-after-commit",
		ExecutionID:              "exec-crash-after-commit",
		MigrationID:              "mig-crash-1",
		RevisionID:               "rev-crash-1",
		Version:                  1,
		Direction:                contracts.DirectionApply,
		Mode:                     contracts.ModeNormal,
		ActorID:                  "user-1",
		TargetDatabaseID:         "db-1",
		TargetConnectionRevision: 1,
		ExpectedActiveHead:       "",
		PolicyVersion:            1,
		UpSQL:                    "INSERT INTO ledger_entries (code) VALUES ('ONCE_ONLY');",
		DownSQL:                  "DELETE FROM ledger_entries WHERE code = 'ONCE_ONLY';",
	}
	plan.PlanChecksum = plan.ComputeChecksum()

	// 1. Worker 1 executes and commits on the target DB, then crashes before updating the platform queue.
	ordExec := NewOrdinaryExecutor()
	res1, err := ordExec.Execute(ctx, buildExecutionEnv(conn1, plan, "job-crash-1", "att-crash-1"))
	if err != nil || res1.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("Worker 1 target commit failed: res=%+v err=%v", res1, err)
	}
	_ = conn1.Close() // Worker 1 process dies, releasing its PostgreSQL session.

	if len(targetDB.executedUserSQL) != 1 {
		t.Fatalf("len(executedUserSQL) after Worker 1 commit = %d, want 1", len(targetDB.executedUserSQL))
	}

	// 2. Worker 2 claims the job on a new connection and runs through RecoveryExecutor (NewDispatchExecutor).
	conn2, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn2.Close() }()

	gates := newMemoryGateStore()
	dispatchExec := NewDispatchExecutor(gates, nil)
	res2, err := dispatchExec.Execute(ctx, buildExecutionEnv(conn2, plan, "job-crash-1", "att-crash-2"))
	if err != nil {
		t.Fatalf("Worker 2 RecoveryExecutor error = %v", err)
	}
	if res2.JobStatus != contracts.JobStatusSuccess || res2.AttemptStatus != contracts.AttemptStatusCommitted {
		t.Fatalf("Worker 2 reconciliation result = %+v, want SUCCESS/COMMITTED", res2)
	}

	// Verify the user SQL was NOT executed a second time!
	if len(targetDB.executedUserSQL) != 1 {
		t.Fatalf("len(executedUserSQL) after Worker 2 recovery = %d, want 1 (must not re-execute committed SQL)",
			len(targetDB.executedUserSQL))
	}
}

// TestFailpointMidReverseCompensationAndResumeToCompletion verifies that a
// failure halfway through reverse batch compensation sets PARTIALLY_REVERTED
// and a subsequent compensation resumes from the remaining batch to completion.
func TestFailpointMidReverseCompensationAndResumeToCompletion(t *testing.T) {
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
		60: "PENDING",
	})
	// Fail on forward batch 4 (doesn't exist; let's fail on batch 3 so batches 1 and 2 commit).
	engine.failOnBatchNo = 3
	engine.failBatchErr = errors.New("forward batch 3 failpoint")

	sqlDB := sql.OpenDB(fakeBatchEngineConnector{db: engine})
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	gates := newMemoryGateStore()
	dispatch := NewDispatchExecutor(gates, nil)

	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	resUp, err := dispatch.Execute(ctx, buildExecutionEnv(conn, applyPlan, "job-up", "att-up"))
	if err != nil || resUp.JobStatus != contracts.JobStatusPartial {
		t.Fatalf("forward apply expected PARTIAL, got res=%+v err=%v", resUp, err)
	}

	// Fail reverse compensation on batch 1 (after batch 2 is reverted) -> PARTIALLY_REVERTED.
	engine.failOnBatchNo = 1
	engine.failBatchErr = errors.New("mid-compensation failpoint on batch 1")

	compPlan := sampleBatchPlan(contracts.DirectionCompensate)
	resComp1, err := dispatch.Execute(ctx, buildExecutionEnv(conn, compPlan, "job-comp-1", "att-comp-1"))
	if err != nil || resComp1.JobStatus != contracts.JobStatusPartiallyReverted {
		t.Fatalf("expected PARTIALLY_REVERTED on mid-compensation failure, got res=%+v err=%v", resComp1, err)
	}

	// Resume compensation -> finishes reverting batch 1 without repeating batch 2.
	resComp2, err := dispatch.Execute(ctx, buildExecutionEnv(conn, compPlan, "job-comp-2", "att-comp-2"))
	if err != nil || resComp2.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("expected SUCCESS on resumed compensation, got res=%+v err=%v", resComp2, err)
	}

	if !reflect.DeepEqual(engine.compensatedBatchOrder, []int{2, 1}) {
		t.Fatalf("compensatedBatchOrder = %v, want [2 1]", engine.compensatedBatchOrder)
	}
}

// TestPostgresLostCommitAcknowledgementReconciliationEndToEnd (F03 end-to-end on real PostgreSQL)
// simulates a worker that executes and commits migration transactions on real PostgreSQL target
// (persisting durable commit proof into if3110_platform.execution_commits), but crashes before
// reporting success to the platform queue (leaving the job in UNKNOWN state).
// When the replacement worker runs ProcessOnce, its preflight reconciliation detects the
// target commit proof and transitions the job to SUCCESS without re-executing SQL.
func TestPostgresLostCommitAcknowledgementReconciliationEndToEnd(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)
	platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "lost_ack")
	targetDB := openRealTargetTestDB(t, targetDSN)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, _ = targetDB.ExecContext(ctx, "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
	if err := EnsureBatchSchemaOnExecer(ctx, targetDB); err != nil {
		t.Fatalf("EnsureBatchSchemaOnExecer: %v", err)
	}

	tbl := fmt.Sprintf("lost_ack_tbl_%d", time.Now().UnixNano()%100000)
	if _, err := targetDB.ExecContext(ctx, fmt.Sprintf("CREATE TABLE %s (id INT PRIMARY KEY, val TEXT);", tbl)); err != nil {
		t.Fatalf("create target test table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = targetDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS %s;", tbl))
		_, _ = targetDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
	})

	jobStore := jobs.NewPostgresJobStore(platformDB).WithDefaultMaxRetries(3)
	provider := newRealTargetConnProvider(targetDB)

	plan := seedApprovedPlatformExecutionPlan(
		t, ctx, platformDB, "db-target-ack", 1, contracts.ModeNormal, contracts.DirectionApply,
		fmt.Sprintf("INSERT INTO %s (id, val) VALUES (101, 'committed_safely');", tbl),
		fmt.Sprintf("DELETE FROM %s WHERE id = 101;", tbl),
		"", contracts.BatchConfig{},
	)

	pubJob, err := jobStore.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "idem-lost-ack-1"})
	if err != nil {
		t.Fatalf("publish job: %v", err)
	}

	// Step 1: Worker 1 claims the job and executes it to COMMIT on the target database
	claimed, err := jobStore.ClaimNextDue(ctx, "worker-lost-1", 30*time.Second)
	if err != nil {
		t.Fatalf("worker-lost-1 claim failed: %v", err)
	}

	targetConn, _, err := provider.AcquireExecutorConn(ctx, claimed.Job.DatabaseID)
	if err != nil {
		t.Fatalf("acquire target conn: %v", err)
	}
	lock, err := AcquireTargetSessionLock(ctx, targetConn)
	if err != nil {
		t.Fatalf("acquire target lock: %v", err)
	}

	ordExec := NewOrdinaryExecutor()
	res, err := ordExec.Execute(ctx, buildExecutionEnv(targetConn, claimed.Job.Plan, string(claimed.Job.ID), string(claimed.Attempt.ID)))
	if err != nil || res.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("worker-lost-1 target execution failed: res=%+v err=%v", res, err)
	}

	// Worker 1 CRASHES immediately after target commit: connection and lock close,
	// but CompleteAttempt is NEVER called on the platform queue.
	_ = lock.Release(ctx)

	gates := NewPostgresGateStore(platformDB)
	if err := gates.SetGate(ctx, pubJob.DatabaseID, pubJob.ExecutionID, pubJob.ID, contracts.GateReasonUnknown, "worker died before acknowledging commit"); err != nil {
		t.Fatalf("set platform unknown gate: %v", err)
	}
	if err := SetTargetMigrationGate(ctx, targetDB, pubJob.ExecutionID, contracts.GateReasonUnknown); err != nil {
		t.Fatalf("set target unknown gate: %v", err)
	}

	// In the platform queue, the job becomes UNKNOWN (simulating crash acknowledgment loss)
	_, err = platformDB.ExecContext(ctx, `
		UPDATE jobs
		SET status = 'UNKNOWN',
		    last_error_code = 'COMMIT_OUTCOME_UNKNOWN',
		    last_error_message = 'worker died before acknowledging commit',
		    lease_owner = '',
		    lease_token = '',
		    available_at = NOW() - INTERVAL '1 minute',
		    lease_expires_at = NOW() - INTERVAL '1 minute'
		WHERE id = $1
	`, pubJob.ID)
	if err != nil {
		t.Fatalf("simulate crash update to UNKNOWN: %v", err)
	}

	var countBefore int
	if err := targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE id = 101", tbl)).Scan(&countBefore); err != nil || countBefore != 1 {
		t.Fatalf("target rows before recovery = %d, want 1", countBefore)
	}

	var proofCount int
	if err := targetDB.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.execution_commits WHERE execution_id = $1`, plan.ExecutionID).Scan(&proofCount); err != nil || proofCount < 1 {
		t.Fatalf("target execution_commits proof count = %d, want >= 1", proofCount)
	}

	// Step 2: Worker 2 runs ProcessOnce with RecoveryExecutor
	batchExec := NewBatchExecutor(gates, jobStore)
	modeExec := NewModeDispatchExecutor(NewOrdinaryExecutor(), batchExec)
	recoveryExec := NewRecoveryExecutor(modeExec, gates)

	w2, err := NewWorker(WorkerConfig{
		WorkerID:     "worker-recovery-2",
		Concurrency:  1,
		Queue:        jobStore,
		ConnProvider: provider,
		Executor:     recoveryExec,
	})
	if err != nil {
		t.Fatalf("new worker 2: %v", err)
	}

	processed, err := w2.ProcessOnce(ctx, "worker-recovery-2")
	if err != nil {
		t.Fatalf("worker 2 ProcessOnce reconciliation error: %v", err)
	}
	if !processed {
		t.Fatal("worker 2 should have claimed and processed the UNKNOWN job")
	}

	// Step 3: Verify the job is now SUCCESS in platform queue, gate is cleared, and SQL was NOT re-executed
	var reconciledStatus string
	if err := platformDB.QueryRowContext(ctx, "SELECT status FROM jobs WHERE id = $1", string(pubJob.ID)).Scan(&reconciledStatus); err != nil {
		t.Fatalf("get reconciled job: %v", err)
	}
	if reconciledStatus != string(contracts.JobStatusSuccess) {
		t.Fatalf("reconciled job status = %s, want SUCCESS", reconciledStatus)
	}
	if gateRec, exists, err := gates.GetGate(ctx, pubJob.DatabaseID); err != nil || exists {
		t.Fatalf("expected UNKNOWN gate cleared, got exists=%v rec=%+v err=%v", exists, gateRec, err)
	}
	headAfter, err := ReadActiveHead(ctx, targetDB)
	if err != nil {
		t.Fatalf("read target head after recovery: %v", err)
	}
	if headAfter.ExecutionID != plan.ExecutionID || headAfter.UnresolvedReason != "" {
		t.Fatalf("unexpected target head after recovery: %+v", headAfter)
	}

	var countAfter int
	if err := targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE id = 101", tbl)).Scan(&countAfter); err != nil || countAfter != 1 {
		t.Fatalf("target rows after recovery = %d, want exactly 1 (no re-execution)", countAfter)
	}
}

// TestPostgresMidBatchCrashAndUnsafeCompensationEndToEnd (F01 + F02 end-to-end on real PostgreSQL)
// verifies that:
//  1. When a batch execution crashes after Batch 1 commits, the job becomes PARTIAL, leaving
//     durable pre-image and post-image checkpoints in if3110_platform.batch_recovery_rows.
//  2. If an external transaction modifies any committed Batch 1 target row before compensation,
//     COMPENSATE detects post-image mismatch with FOR UPDATE OF r, t, returning UNSAFE_BATCH_COMPENSATION
//     and refusing to overwrite the external change.
//  3. When an unmodified SUCCESS batch migration is rolled back (DirectionRollback), the target rows
//     are cleanly restored to their original values and active_head is updated.
func TestPostgresMidBatchCrashAndUnsafeCompensationEndToEnd(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)

	t.Run("PartialAndUnsafeCompensation", func(t *testing.T) {
		platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "batch_unsafe")
		targetDB := openRealTargetTestDB(t, targetDSN)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_, _ = targetDB.ExecContext(ctx, "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
		if err := EnsureBatchSchemaOnExecer(ctx, targetDB); err != nil {
			t.Fatalf("EnsureBatchSchemaOnExecer: %v", err)
		}

		tbl := fmt.Sprintf("batch_fp_tbl_%d", time.Now().UnixNano()%100000)
		createTableSQL := fmt.Sprintf(`
			CREATE TABLE %s (
				id INT PRIMARY KEY,
				status TEXT NOT NULL,
				val INT NOT NULL
			);
			INSERT INTO %s (id, status, val) VALUES
				(10, 'PENDING', 100),
				(20, 'PENDING', 200),
				(30, 'PENDING', 300),
				(40, 'PENDING', 400);
		`, tbl, tbl)
		if _, err := targetDB.ExecContext(ctx, createTableSQL); err != nil {
			t.Fatalf("setup target table: %v", err)
		}
		t.Cleanup(func() {
			_, _ = targetDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS %s;", tbl))
			_, _ = targetDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
		})

		jobStore := jobs.NewPostgresJobStore(platformDB)
		gates := NewPostgresGateStore(platformDB)

		batchCfg := contracts.BatchConfig{
			TableSchema:      "public",
			TableName:        tbl,
			PrimaryKeyColumn: "id",
			ScopeWhere:       "status = 'PENDING'",
			BatchSize:        2,
		}

		plan := seedApprovedPlatformExecutionPlan(
			t, ctx, platformDB, "db-batch-target", 1, contracts.ModeBatch, contracts.DirectionApply,
			fmt.Sprintf("UPDATE public.%s SET status = 'MIGRATED', val = val + 15 WHERE status = 'PENDING';", tbl),
			fmt.Sprintf("UPDATE public.%s SET status = 'PENDING', val = val - 15 WHERE status = 'MIGRATED';", tbl),
			"", batchCfg,
		)
		if _, err := jobStore.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "idem-batch-fp-1"}); err != nil {
			t.Fatalf("publish batch job: %v", err)
		}
		claimed, err := jobStore.ClaimNextDue(ctx, "worker-batch-1", 30*time.Second)
		if err != nil {
			t.Fatalf("claim batch job: %v", err)
		}

		failAtBatch2Validator := contracts.BatchBoundaryRevalidatorFunc(func(_ context.Context, _ contracts.ExecutionPlan) error {
			return errors.New("mid-batch failpoint simulation before batch 2")
		})

		batchExec := NewBatchExecutor(gates, jobStore).WithBoundaryRevalidator(failAtBatch2Validator)

		targetConn, err := targetDB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire target conn: %v", err)
		}
		defer targetConn.Close()

		lock, err := AcquireTargetSessionLock(ctx, targetConn)
		if err != nil {
			t.Fatalf("acquire lock: %v", err)
		}
		defer func() { _ = lock.Release(ctx) }()

		env := ExecutionEnv{
			Claimed: claimed,
			Conn:    targetConn,
			Lock:    lock,
		}

		res, err := batchExec.Execute(ctx, env)
		if err != nil {
			t.Fatalf("batchExec.Execute error: %v", err)
		}
		if res.JobStatus != contracts.JobStatusPartial {
			t.Fatalf("JobStatus = %s, want PARTIAL (code=%s msg=%s)", res.JobStatus, res.ErrorCode, res.ErrorMessage)
		}
		if res.CommittedBatches != 1 || res.CommittedRows != 2 {
			t.Fatalf("counters: batches=%d rows=%d, want 1 batch and 2 rows", res.CommittedBatches, res.CommittedRows)
		}
		if _, _, err := jobStore.CompleteAttempt(ctx, jobs.CompleteAttemptInput{
			JobID:               claimed.Job.ID,
			AttemptID:           claimed.Attempt.ID,
			LeaseToken:          claimed.Job.LeaseToken,
			JobStatus:           res.JobStatus,
			AttemptStatus:       res.AttemptStatus,
			ExecutedSQL:         res.ExecutedSQL,
			ErrorCode:           res.ErrorCode,
			ErrorMessage:        res.ErrorMessage,
			CommittedBatches:    res.CommittedBatches,
			CommittedRows:       res.CommittedRows,
			TotalScopeRows:      res.TotalScopeRows,
			LastCommittedCursor: res.LastCommittedCursor,
		}); err != nil {
			t.Fatalf("complete partial attempt: %v", err)
		}

		var val10, val30 int
		var st10, st30 string
		_ = targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT status, val FROM %s WHERE id = 10", tbl)).Scan(&st10, &val10)
		_ = targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT status, val FROM %s WHERE id = 30", tbl)).Scan(&st30, &val30)
		if st10 != "MIGRATED" || val10 != 115 {
			t.Fatalf("row 10 = (%s, %d), want (MIGRATED, 115)", st10, val10)
		}
		if st30 != "PENDING" || val30 != 300 {
			t.Fatalf("row 30 = (%s, %d), want (PENDING, 300)", st30, val30)
		}

		// External transaction tampers with row 10 in target database
		_, err = targetDB.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET status = 'TAMPERED', val = 9999 WHERE id = 10", tbl))
		if err != nil {
			t.Fatalf("tamper update: %v", err)
		}

		// Run COMPENSATE on the partially committed batch
		compPlan := plan
		compPlan.ExecutionID = plan.ExecutionID + "-comp"
		compPlan.Direction = contracts.DirectionCompensate
		compPlan.OriginExecutionID = plan.ExecutionID
		compPlan.PlanChecksum = compPlan.ComputeChecksum()

		compensateExec := NewBatchExecutor(gates, nil)
		compEnv := buildExecutionEnv(targetConn, compPlan, "job-batch-fp-comp", "att-batch-fp-comp")
		compEnv.Lock = lock

		resComp, compErr := compensateExec.Execute(ctx, compEnv)
		isUnsafe := errors.Is(compErr, ErrUnsafeBatchCompensation) ||
			(resComp.ErrorCode == "UNSAFE_BATCH_COMPENSATION") ||
			strings.Contains(fmt.Sprint(compErr), "unsafe batch compensation") ||
			strings.Contains(resComp.ErrorMessage, "unsafe batch compensation")
		if !isUnsafe {
			t.Fatalf("expected unsafe batch compensation error, got res=%+v err=%v", resComp, compErr)
		}

		var finalVal10 int
		var finalSt10 string
		_ = targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT status, val FROM %s WHERE id = 10", tbl)).Scan(&finalSt10, &finalVal10)
		if finalSt10 != "TAMPERED" || finalVal10 != 9999 {
			t.Fatalf("tampered row 10 was overwritten: (%s, %d), want (TAMPERED, 9999)", finalSt10, finalVal10)
		}
	})

	t.Run("CleanBatchApplyAndRollback", func(t *testing.T) {
		platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "batch_rb")
		targetDB := openRealTargetTestDB(t, targetDSN)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_, _ = targetDB.ExecContext(ctx, "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
		if err := EnsureBatchSchemaOnExecer(ctx, targetDB); err != nil {
			t.Fatalf("EnsureBatchSchemaOnExecer: %v", err)
		}

		tbl := fmt.Sprintf("batch_rb_tbl_%d", time.Now().UnixNano()%100000)
		createTableSQL := fmt.Sprintf(`
			CREATE TABLE %s (
				id INT PRIMARY KEY,
				status TEXT NOT NULL,
				val INT NOT NULL
			);
			INSERT INTO %s (id, status, val) VALUES
				(1, 'PENDING', 100),
				(2, 'PENDING', 200),
				(3, 'PENDING', 300),
				(4, 'PENDING', 400);
		`, tbl, tbl)
		if _, err := targetDB.ExecContext(ctx, createTableSQL); err != nil {
			t.Fatalf("setup target table: %v", err)
		}
		t.Cleanup(func() {
			_, _ = targetDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS %s;", tbl))
			_, _ = targetDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS if3110_platform CASCADE")
		})

		jobStore := jobs.NewPostgresJobStore(platformDB)
		gates := NewPostgresGateStore(platformDB)

		batchCfg := contracts.BatchConfig{
			TableSchema:      "public",
			TableName:        tbl,
			PrimaryKeyColumn: "id",
			ScopeWhere:       "status = 'PENDING'",
			BatchSize:        2,
		}

		applyPlan := seedApprovedPlatformExecutionPlan(
			t, ctx, platformDB, "db-batch-clean", 1, contracts.ModeBatch, contracts.DirectionApply,
			fmt.Sprintf("UPDATE public.%s SET status = 'MIGRATED', val = val + 15 WHERE status = 'PENDING';", tbl),
			fmt.Sprintf("UPDATE public.%s SET status = 'PENDING', val = val - 15 WHERE status = 'MIGRATED';", tbl),
			"", batchCfg,
		)
		if _, err := jobStore.Publish(ctx, jobs.PublishInput{Plan: applyPlan, IdempotencyKey: "idem-batch-clean-1"}); err != nil {
			t.Fatalf("publish clean batch job: %v", err)
		}
		claimedApply, err := jobStore.ClaimNextDue(ctx, "worker-batch-clean", 30*time.Second)
		if err != nil {
			t.Fatalf("claim clean batch job: %v", err)
		}

		targetConn, err := targetDB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire target conn: %v", err)
		}
		defer targetConn.Close()

		lock, err := AcquireTargetSessionLock(ctx, targetConn)
		if err != nil {
			t.Fatalf("acquire lock: %v", err)
		}
		defer func() { _ = lock.Release(ctx) }()

		batchExec := NewBatchExecutor(gates, jobStore)
		resApply, err := batchExec.Execute(ctx, ExecutionEnv{
			Claimed: claimedApply,
			Conn:    targetConn,
			Lock:    lock,
		})
		if err != nil || resApply.JobStatus != contracts.JobStatusSuccess {
			t.Fatalf("clean batch apply failed: res=%+v err=%v", resApply, err)
		}
		if resApply.CommittedBatches != 2 || resApply.CommittedRows != 4 {
			t.Fatalf("apply counters: batches=%d rows=%d, want 2 batches and 4 rows", resApply.CommittedBatches, resApply.CommittedRows)
		}

		rollbackPlan := applyPlan
		rollbackPlan.RequestID = applyPlan.RequestID + "-rb"
		rollbackPlan.ExecutionID = applyPlan.ExecutionID + "-rb"
		rollbackPlan.Direction = contracts.DirectionRollback
		rollbackPlan.ExpectedActiveHead = applyPlan.ExecutionID
		rollbackPlan.OriginExecutionID = applyPlan.ExecutionID
		rollbackPlan.PlanChecksum = rollbackPlan.ComputeChecksum()

		resRollback, err := NewBatchExecutor(gates, nil).Execute(ctx, buildExecutionEnv(targetConn, rollbackPlan, "job-batch-clean-rb", "att-batch-clean-rb"))
		if err != nil || resRollback.JobStatus != contracts.JobStatusSuccess {
			t.Fatalf("clean batch rollback failed: res=%+v err=%v", resRollback, err)
		}

		var pendingSum int
		if err := targetDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COALESCE(SUM(val), 0) FROM %s WHERE status = 'PENDING'", tbl)).Scan(&pendingSum); err != nil {
			t.Fatalf("sum reverted rows: %v", err)
		}
		if pendingSum != 1000 {
			t.Fatalf("sum of reverted PENDING rows = %d, want 1000", pendingSum)
		}

		headAfterRollback, err := ReadActiveHead(ctx, targetConn)
		if err != nil {
			t.Fatalf("read active head after rollback: %v", err)
		}
		if headAfterRollback.ExecutionID != "" || headAfterRollback.UnresolvedReason != "" {
			t.Fatalf("expected active_head rewound to empty after rollback, got %+v", headAfterRollback)
		}
	})
}
