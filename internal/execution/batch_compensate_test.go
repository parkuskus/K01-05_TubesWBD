package execution

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"if3110.local/db-platform/internal/contracts"
)

func TestBuildBatchCompensateSQLRejectsMismatchedUpdateTarget(t *testing.T) {
	cfg := contracts.BatchConfig{TableSchema: "public", TableName: "orders", PrimaryKeyColumn: "id", BatchSize: 10}
	if _, err := BuildBatchCompensateSQL("UPDATE public.payments SET status = 'PENDING'", cfg); !errors.Is(err, ErrInvalidBatchUpdateSQL) {
		t.Fatalf("mismatched compensation target error = %v, want ErrInvalidBatchUpdateSQL", err)
	}
}

func TestBatchCompensateRevertsCommittedBatchesInReverseOrder(t *testing.T) {
	// BATCH-04: Batch 1..2 committed before batch 3 failed; compensation reverts
	// batch 2 then batch 1 in reverse order, clears PARTIAL gate, and keeps
	// active_head at its pre-batch position.
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
	})
	engine.head = contracts.ActiveHeadState{
		MigrationID: "mig-prev-0",
		ExecutionID: "exec-prev-0",
		Version:     0,
	}
	// Fail on batch 3 so batches 1 (10,20) and 2 (30,40) commit first.
	engine.failOnBatchNo = 3
	engine.failBatchErr = errors.New("simulated batch 3 failure")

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

	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	applyPlan.ExpectedActiveHead = "exec-prev-0"
	applyPlan.PlanChecksum = applyPlan.ComputeChecksum()

	envApply := buildExecutionEnv(conn, applyPlan, "job-batch-up", "att-batch-up")
	resApply, err := batchExec.Execute(ctx, envApply)
	if err != nil {
		t.Fatalf("Execute(APPLY) error = %v", err)
	}
	if resApply.JobStatus != contracts.JobStatusPartial {
		t.Fatalf("Execute(APPLY) status = %s, want PARTIAL", resApply.JobStatus)
	}
	if engine.tableRows[10].Status != "MIGRATED" || engine.tableRows[40].Status != "MIGRATED" {
		t.Fatalf("expected rows 10..40 to be MIGRATED after batch 1..2 committed")
	}

	// Execute COMPENSATE plan referencing origin_execution_id = "exec-batch-1".
	compPlan := sampleBatchPlan(contracts.DirectionCompensate)
	compPlan.ExpectedActiveHead = "exec-prev-0"
	compPlan.PlanChecksum = compPlan.ComputeChecksum()

	envComp := buildExecutionEnv(conn, compPlan, "job-batch-comp", "att-batch-comp")
	resComp, err := batchExec.Execute(ctx, envComp)
	if err != nil {
		t.Fatalf("Execute(COMPENSATE) error = %v", err)
	}
	if resComp.JobStatus != contracts.JobStatusSuccess || resComp.AttemptStatus != contracts.AttemptStatusCommitted {
		t.Fatalf("Execute(COMPENSATE) result = %+v, want SUCCESS/COMMITTED", resComp)
	}

	// Assert reverse order: batch 2 must be compensated before batch 1!
	wantOrder := []int{2, 1}
	if !reflect.DeepEqual(engine.compensatedBatchOrder, wantOrder) {
		t.Fatalf("compensatedBatchOrder = %v, want %v (reverse batch order N-1..1)",
			engine.compensatedBatchOrder, wantOrder)
	}

	// Verify all rows 10..50 are back to their pre-batch state ("PENDING").
	for _, id := range []int64{10, 20, 30, 40, 50} {
		if engine.tableRows[id].Status != "PENDING" {
			t.Fatalf("row %d status after compensation = %q, want PENDING", id, engine.tableRows[id].Status)
		}
	}

	// Verify PARTIAL gate is cleared in both control-plane and target DB,
	// and active_head remains at its pre-batch position ("exec-prev-0").
	if _, gated := gates.gates["db-1"]; gated {
		t.Fatalf("expected control-plane gate to be cleared after compensation")
	}
	if engine.head.UnresolvedReason != "" || engine.head.UnresolvedExecutionID != "" {
		t.Fatalf("expected target DB gate to be cleared, got %+v", engine.head)
	}
	if engine.head.ExecutionID != "exec-prev-0" {
		t.Fatalf("active_head after compensation = %q, want exec-prev-0 (pre-batch head)", engine.head.ExecutionID)
	}
}

func TestBatchCompensatePartiallyRevertedAndResumeCompensation(t *testing.T) {
	// BATCH-04: If compensation fails after reverting batch 2 (on batch 1),
	// status and gate transition to PARTIALLY_REVERTED, and a subsequent
	// COMPENSATE resumes from batch 1 without repeating batch 2.
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
	})
	engine.failOnBatchNo = 3
	engine.failBatchErr = errors.New("simulated batch 3 failure")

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

	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	envApply := buildExecutionEnv(conn, applyPlan, "job-batch-up", "att-batch-up")
	_, _ = batchExec.Execute(ctx, envApply)

	// Inject failure when compensating batch 1 (after batch 2 succeeds).
	engine.failOnBatchNo = 1
	engine.failBatchErr = errors.New("simulated down batch 1 failure")

	compPlan := sampleBatchPlan(contracts.DirectionCompensate)
	envComp1 := buildExecutionEnv(conn, compPlan, "job-batch-comp-1", "att-batch-comp-1")
	resComp1, err := batchExec.Execute(ctx, envComp1)
	if err != nil {
		t.Fatalf("first Execute(COMPENSATE) error = %v", err)
	}
	if resComp1.JobStatus != contracts.JobStatusPartiallyReverted {
		t.Fatalf("first Execute(COMPENSATE) status = %s, want PARTIALLY_REVERTED", resComp1.JobStatus)
	}
	if engine.head.UnresolvedReason != contracts.GateReasonPartiallyReverted {
		t.Fatalf("target gate reason = %s, want PARTIALLY_REVERTED", engine.head.UnresolvedReason)
	}
	// Batch 2 (rows 30, 40) was reverted to PENDING; Batch 1 (rows 10, 20) is still MIGRATED.
	if engine.tableRows[30].Status != "PENDING" || engine.tableRows[40].Status != "PENDING" {
		t.Fatalf("expected batch 2 rows (30,40) to be reverted to PENDING")
	}
	if engine.tableRows[10].Status != "MIGRATED" || engine.tableRows[20].Status != "MIGRATED" {
		t.Fatalf("expected batch 1 rows (10,20) to still be MIGRATED")
	}

	// Resume compensation: should only execute batch 1 (not repeat batch 2).
	envComp2 := buildExecutionEnv(conn, compPlan, "job-batch-comp-2", "att-batch-comp-2")
	resComp2, err := batchExec.Execute(ctx, envComp2)
	if err != nil {
		t.Fatalf("second Execute(COMPENSATE) error = %v", err)
	}
	if resComp2.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("second Execute(COMPENSATE) status = %s, want SUCCESS", resComp2.JobStatus)
	}
	wantOrder := []int{2, 1}
	if !reflect.DeepEqual(engine.compensatedBatchOrder, wantOrder) {
		t.Fatalf("compensatedBatchOrder across halt & resume = %v, want %v (batch 2 not repeated)",
			engine.compensatedBatchOrder, wantOrder)
	}
	for _, id := range []int64{10, 20, 30, 40, 50} {
		if engine.tableRows[id].Status != "PENDING" {
			t.Fatalf("row %d status = %q, want PENDING", id, engine.tableRows[id].Status)
		}
	}
}

func TestBatchCompensateAbortsOnExternalPostImageModificationOrIrreversible(t *testing.T) {
	// BATCH-05: If an external write modified or deleted a post-migration row
	// after the batch committed (current_data != after_data), compensation must
	// abort with UNSAFE_BATCH_COMPENSATION and must NOT overwrite newer data.
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
	})
	engine.failOnBatchNo = 3
	engine.failBatchErr = errors.New("simulated batch 3 failure")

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

	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	envApply := buildExecutionEnv(conn, applyPlan, "job-batch-up", "att-batch-up")
	_, _ = batchExec.Execute(ctx, envApply)

	// 1. Test irreversible migration rejection first.
	irrevPlan := sampleBatchPlan(contracts.DirectionCompensate)
	irrevPlan.DownSQL = ""
	irrevPlan.IsIrreversible = true
	irrevPlan.IrreversibleReason = "destructive batch update without down script"
	irrevPlan.PlanChecksum = irrevPlan.ComputeChecksum()
	envIrrev := buildExecutionEnv(conn, irrevPlan, "job-batch-irrev", "att-batch-irrev")
	resIrrev, err := batchExec.Execute(ctx, envIrrev)
	if err != nil {
		t.Fatalf("Execute(irreversible COMPENSATE) error = %v", err)
	}
	if resIrrev.JobStatus != contracts.JobStatusFailed || resIrrev.ErrorCode != "IRREVERSIBLE_MIGRATION" {
		t.Fatalf("irreversible compensation result = %+v, want FAILED / IRREVERSIBLE_MIGRATION", resIrrev)
	}

	// 2. Simulate an external write modifying row 30 (in committed batch 2) after batch 2 committed.
	engine.tableRows[30] = fakeBatchRowData{ID: 30, Status: "SHIPPED_BY_EXTERNAL_APP"}

	compPlan := sampleBatchPlan(contracts.DirectionCompensate)
	envComp := buildExecutionEnv(conn, compPlan, "job-batch-unsafe", "att-batch-unsafe")
	resComp, err := batchExec.Execute(ctx, envComp)
	if err != nil {
		t.Fatalf("Execute(unsafe COMPENSATE) error = %v", err)
	}
	if resComp.JobStatus != contracts.JobStatusFailed || resComp.ErrorCode != "UNSAFE_BATCH_COMPENSATION" {
		t.Fatalf("unsafe compensation result = %+v, want FAILED / UNSAFE_BATCH_COMPENSATION", resComp)
	}
	if !strings.Contains(resComp.ErrorMessage, "unsafe batch compensation") {
		t.Fatalf("expected unsafe batch compensation error message, got %q", resComp.ErrorMessage)
	}

	// Verify the externally modified row 30 was NOT overwritten!
	if engine.tableRows[30].Status != "SHIPPED_BY_EXTERNAL_APP" {
		t.Fatalf("row 30 status = %q, want SHIPPED_BY_EXTERNAL_APP (must not overwrite external write)",
			engine.tableRows[30].Status)
	}
	if len(engine.compensatedBatchOrder) != 0 {
		t.Fatalf("expected 0 batches to be compensated on unsafe post-image mismatch, got %v",
			engine.compensatedBatchOrder)
	}
}

func TestBatchCompensateLocksTargetRowsAndDetectsConcurrentWriteAndDeletion(t *testing.T) {
	// F01: Verify that verifyBatchPostImagesInTx locks target rows with FOR UPDATE OF r, t
	// so an in-flight concurrent write or row deletion that commits while acquiring row locks
	// on t is detected and rejected with UNSAFE_BATCH_COMPENSATION.
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
	})
	engine.failOnBatchNo = 3
	engine.failBatchErr = errors.New("simulated batch 3 failure")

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

	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	envApply := buildExecutionEnv(conn, applyPlan, "job-batch-up", "att-batch-up")
	_, _ = batchExec.Execute(ctx, envApply)

	// 1. Simulate an in-flight external transaction that commits a modification to row 30
	// after the compensation transaction begins, right as FOR UPDATE OF r, t acquires the lock on t.
	engine.onBeforeLockTargetRows = func(_ string, batchNo int) {
		if batchNo == 2 {
			engine.stagedTableRows[30] = fakeBatchRowData{ID: 30, Status: "CONCURRENT_EXTERNAL_COMMIT"}
		}
	}

	compPlan := sampleBatchPlan(contracts.DirectionCompensate)
	envComp := buildExecutionEnv(conn, compPlan, "job-batch-concurrent-write", "att-batch-concurrent-write")
	resComp, err := batchExec.Execute(ctx, envComp)
	if err != nil {
		t.Fatalf("Execute(COMPENSATE concurrent write) error = %v", err)
	}
	if resComp.JobStatus != contracts.JobStatusFailed || resComp.ErrorCode != "UNSAFE_BATCH_COMPENSATION" {
		t.Fatalf("concurrent write compensation result = %+v, want FAILED / UNSAFE_BATCH_COMPENSATION", resComp)
	}
	if !strings.Contains(resComp.ErrorMessage, "batch 2, row_id 30") {
		t.Fatalf("expected error message to cite batch 2, row_id 30, got %q", resComp.ErrorMessage)
	}

	// 2. Simulate an external deletion of row 40 (so INNER JOIN ... FOR UPDATE OF r, t returns fewer rows).
	engine.onBeforeLockTargetRows = nil
	delete(engine.tableRows, 40)

	envCompDel := buildExecutionEnv(conn, compPlan, "job-batch-deleted-row", "att-batch-deleted-row")
	resCompDel, err := batchExec.Execute(ctx, envCompDel)
	if err != nil {
		t.Fatalf("Execute(COMPENSATE deleted row) error = %v", err)
	}
	if resCompDel.JobStatus != contracts.JobStatusFailed || resCompDel.ErrorCode != "UNSAFE_BATCH_COMPENSATION" {
		t.Fatalf("deleted row compensation result = %+v, want FAILED / UNSAFE_BATCH_COMPENSATION", resCompDel)
	}
	if !strings.Contains(resCompDel.ErrorMessage, "batch 2, row_id 40") {
		t.Fatalf("expected error message to cite batch 2, row_id 40, got %q", resCompDel.ErrorMessage)
	}
}

func TestBatchRollbackOfCompletedMigrationRevertsActiveHeadAndAppendsRollbackHistory(t *testing.T) {
	// F02: When rolling back a completed SUCCESS batch migration (Direction == DirectionRollback),
	// finalizeBatchCompensation must revert active_head to the previous head in database_migration_state,
	// append a ROLLBACK event to migration_history_v2, and record a FINALIZE proof in execution_commits.
	engine := newFakeBatchEngineDB(map[int64]string{
		10: "PENDING",
		20: "PENDING",
		30: "PENDING",
		40: "PENDING",
		50: "PENDING",
	})
	engine.head = contracts.ActiveHeadState{
		MigrationID: "mig-prev-0",
		ExecutionID: "exec-prev-0",
		Version:     1,
	}
	engine.history = []contracts.CommitHistoryEvent{
		{
			ID:          1,
			ExecutionID: "exec-prev-0",
			MigrationID: "mig-prev-0",
			Version:     1,
			Direction:   contracts.DirectionApply,
			Mode:        contracts.ModeNormal,
			HeadBefore:  "",
			HeadAfter:   "exec-prev-0",
		},
	}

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

	// 1. Apply batch migration v2 to completion (SUCCESS).
	applyPlan := sampleBatchPlan(contracts.DirectionApply)
	applyPlan.Version = 2
	applyPlan.ExpectedActiveHead = "exec-prev-0"
	applyPlan.PlanChecksum = applyPlan.ComputeChecksum()

	envApply := buildExecutionEnv(conn, applyPlan, "job-batch-v2-apply", "att-batch-v2-apply")
	resApply, err := batchExec.Execute(ctx, envApply)
	if err != nil {
		t.Fatalf("Execute(APPLY) error = %v", err)
	}
	if resApply.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("Execute(APPLY) status = %s, want SUCCESS", resApply.JobStatus)
	}
	if engine.head.ExecutionID != "exec-batch-1" || engine.head.Version != 2 {
		t.Fatalf("active_head after APPLY = %+v, want exec-batch-1 (v2)", engine.head)
	}

	// 2. Roll back the completed batch migration (DirectionRollback).
	rollbackPlan := sampleBatchPlan(contracts.DirectionRollback)
	rollbackPlan.ExecutionID = "exec-batch-rollback-1"
	rollbackPlan.OriginExecutionID = "exec-batch-1"
	rollbackPlan.Version = 2
	rollbackPlan.ExpectedActiveHead = "exec-batch-1"
	rollbackPlan.PlanChecksum = rollbackPlan.ComputeChecksum()

	envRollback := buildExecutionEnv(conn, rollbackPlan, "job-batch-v2-rollback", "att-batch-v2-rollback")
	resRollback, err := batchExec.Execute(ctx, envRollback)
	if err != nil {
		t.Fatalf("Execute(ROLLBACK) error = %v", err)
	}
	if resRollback.JobStatus != contracts.JobStatusSuccess || resRollback.AttemptStatus != contracts.AttemptStatusCommitted {
		t.Fatalf("Execute(ROLLBACK) result = %+v, want SUCCESS/COMMITTED", resRollback)
	}

	// Verify all 3 batches were reverted in reverse order (3, 2, 1) and rows restored to PENDING.
	wantOrder := []int{3, 2, 1}
	if !reflect.DeepEqual(engine.compensatedBatchOrder, wantOrder) {
		t.Fatalf("compensatedBatchOrder = %v, want %v", engine.compensatedBatchOrder, wantOrder)
	}
	for _, id := range []int64{10, 20, 30, 40, 50} {
		if engine.tableRows[id].Status != "PENDING" {
			t.Fatalf("row %d status after rollback = %q, want PENDING", id, engine.tableRows[id].Status)
		}
	}

	// Verify active_head reverted to exec-prev-0 (mig-prev-0, version 1).
	if engine.head.ExecutionID != "exec-prev-0" || engine.head.MigrationID != "mig-prev-0" || engine.head.Version != 1 {
		t.Fatalf("active_head after batch ROLLBACK = %+v, want exec-prev-0 / mig-prev-0 / v1", engine.head)
	}
	if engine.head.UnresolvedExecutionID != "" || engine.head.UnresolvedReason != "" {
		t.Fatalf("expected no unresolved gate after batch ROLLBACK, got %+v", engine.head)
	}

	// Verify ROLLBACK event was appended to migration_history_v2.
	if len(engine.history) != 3 {
		t.Fatalf("len(history) = %d, want 3 (v1 APPLY, v2 APPLY, v2 ROLLBACK)", len(engine.history))
	}
	rbEvent := engine.history[2]
	if rbEvent.Direction != contracts.DirectionRollback ||
		rbEvent.Mode != contracts.ModeBatch ||
		rbEvent.ExecutionID != "exec-batch-rollback-1" ||
		rbEvent.RevertsExecutionID != "exec-batch-1" ||
		rbEvent.HeadBefore != "exec-batch-1" ||
		rbEvent.HeadAfter != "exec-prev-0" {
		t.Fatalf("unexpected batch rollback history event: %+v", rbEvent)
	}

	// Verify FINALIZE commit proof was written for exec-batch-rollback-1.
	if _, ok := engine.proofs["exec-batch-rollback-1|FINALIZE|0"]; !ok {
		t.Fatalf("expected FINALIZE commit proof for exec-batch-rollback-1 in execution_commits")
	}
}
