package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/telemetry"
)

func TestPostgresAttemptHistorySurvivesRollbackRetryAndSuccessfulDown(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)
	db, _ := openIsolatedPlatformTestDB(t, platformDSN, "attempt_history")
	target := openRealTargetTestDB(t, targetDSN)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, q := range []string{`DROP SCHEMA IF EXISTS if3110_platform CASCADE`, `DROP SCHEMA IF EXISTS history_fixture CASCADE`, `CREATE SCHEMA history_fixture`, `CREATE SEQUENCE history_fixture.retry`, `CREATE SEQUENCE history_fixture.down_retry`} {
		if _, err := target.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		target.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS history_fixture CASCADE`)
		target.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
	})
	up := `CREATE TABLE history_fixture.items(id int PRIMARY KEY, value text);
 DO $$ BEGIN IF nextval('history_fixture.retry') = 1 THEN RAISE EXCEPTION 'retry fixture' USING ERRCODE='40001'; END IF; END $$;
 INSERT INTO history_fixture.items VALUES (1, 'immutable literal');`
	down := `DO $$ BEGIN IF nextval('history_fixture.down_retry') = 1 THEN RAISE EXCEPTION 'down fixture' USING ERRCODE='40001'; END IF; END $$;
 DROP TABLE history_fixture.items;`
	plan := seedApprovedPlatformExecutionPlan(t, ctx, db, "history", 1, contracts.ModeNormal, contracts.DirectionApply, up, down, "", contracts.BatchConfig{})
	now := time.Now().UTC()
	store := jobs.NewPostgresJobStore(db).WithClock(func() time.Time { return now })
	job, err := store.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "history-apply"})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := telemetry.NewLogger(&logs)
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	worker, err := NewWorker(WorkerConfig{Queue: store, ConnProvider: newRealTargetConnProvider(target), HeadReader: TargetHeadReader{}, Revalidator: NewPlatformRevalidator(db, nil, nil), Executor: NewDispatchExecutor(nil, store), Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	process := func() {
		t.Helper()
		done, err := worker.ProcessOnce(ctx, "history-worker")
		if err != nil || !done {
			t.Fatalf("process %v %v", done, err)
		}
	}
	history := func(hide bool) []contracts.AttemptHistory {
		t.Helper()
		rows, err := store.ListAttemptHistoryPage(ctx, plan.TargetDatabaseID, time.Time{}, "", 100, hide)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	process()
	first := history(false)
	if len(first) != 1 || first[0].Status != contracts.JobStatusFailed || first[0].ExecutedSQL != up || first[0].ActorID != plan.ActorID || first[0].RevisionID != plan.RevisionID || first[0].Version != "1" || first[0].SQLCapture != "DISPATCHED" || first[0].PlanChecksum != plan.PlanChecksum {
		t.Fatalf("failed audit: %+v", first)
	}
	var table *string
	if err := target.QueryRowContext(ctx, `SELECT to_regclass('history_fixture.items')::text`).Scan(&table); err != nil || table != nil {
		t.Fatalf("failed target transaction leaked table: %v %v", table, err)
	}
	head, err := ReadActiveHead(ctx, target)
	if err != nil || head.ExecutionID != "" {
		t.Fatalf("failed attempt became head: %+v %v", head, err)
	}
	proofs, err := ReadCommitHistory(ctx, target)
	if err != nil || len(proofs) != 0 {
		t.Fatalf("failed attempt became proof: %+v %v", proofs, err)
	}
	before, _ := json.Marshal(first[0])
	now = now.Add(time.Minute) // Existing bounded automatic retry, no new forward path.
	process()
	rows := history(false)
	if len(rows) != 2 || rows[1].Status != contracts.JobStatusSuccess || rows[0].AttemptID == rows[1].AttemptID || rows[0].ExecutionID != rows[1].ExecutionID || rows[1].ExecutedSQL != up {
		t.Fatalf("retry audits: %+v", rows)
	}
	after, _ := json.Marshal(rows[0])
	if !bytes.Equal(before, after) {
		t.Fatal("retry overwrote failed audit")
	}

	now = now.Add(time.Second)

	// Approved rollback fixture: same immutable migration/revision, a fresh
	// request and votes, then the production durable publisher and worker.
	var requestID string
	err = db.QueryRowContext(ctx, `INSERT INTO operation_requests(database_id,migration_id,revision,direction,expected_head,origin_execution_id,connection_revision,policy_version,revision_checksum,checksum,status,review_round,created_by)
 SELECT database_id,migration_id,revision,'ROLLBACK',$2,$2,connection_revision,policy_version,revision_checksum,checksum,'APPROVED',2,created_by FROM operation_requests WHERE id=$1 RETURNING id::text`, plan.RequestID, plan.ExecutionID).Scan(&requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO approval_requirements SELECT $2,group_id,leader_user_id,grant_level FROM approval_requirements WHERE request_id=$1`, plan.RequestID, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO approval_votes(request_id,review_round,group_id,migration_revision,checksum,actor_id,decision) SELECT $2,2,group_id,migration_revision,checksum,actor_id,decision FROM approval_votes WHERE request_id=$1`, plan.RequestID, requestID); err != nil {
		t.Fatal(err)
	}
	rollback := plan
	rollback.RequestID = contracts.OperationRequestID(requestID)
	rollback.ExecutionID = "history-rollback"
	rollback.Direction = contracts.DirectionRollback
	rollback.OriginExecutionID = plan.ExecutionID
	rollback.ExpectedActiveHead = plan.ExecutionID
	rollback.PlanChecksum = rollback.ComputeChecksum()
	if _, err = store.Publish(ctx, jobs.PublishInput{Plan: rollback, IdempotencyKey: "history-down"}); err != nil {
		t.Fatal(err)
	}
	process()
	rows = history(true)
	if len(rows) != 3 || rows[2].Status != contracts.JobStatusFailed || rows[2].RevertsExecutionID != "" {
		t.Fatalf("failed down hid history: %+v", rows)
	}
	now = now.Add(time.Minute)
	process()
	rows = history(true)
	if len(rows) != 2 || rows[0].Status != contracts.JobStatusFailed || rows[1].Status != contracts.JobStatusFailed {
		t.Fatalf("hide rollback removed failed attempts: %+v", rows)
	}
	all := history(false)
	if len(all) != 4 || all[3].RevertsExecutionID != plan.ExecutionID {
		t.Fatalf("all audits: %+v", all)
	}

	// Current operational/reference edits cannot alter the finalized audit.
	if _, err = db.ExecContext(ctx, `UPDATE job_attempts SET executed_sql='changed operational SQL' WHERE id=$1`, first[0].AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE users SET username='renamed-history-actor' WHERE id=$1`, plan.ActorID); err != nil {
		t.Fatal(err)
	}
	after, _ = json.Marshal(history(false)[0])
	if !bytes.Equal(before, after) {
		t.Fatal("snapshot followed mutable references")
	}
	for _, query := range []string{`UPDATE migration_attempt_history SET executed_sql='tampered' WHERE attempt_id=$1`, `DELETE FROM migration_attempt_history WHERE attempt_id=$1`, `UPDATE migration_attempt_sql SET query='tampered' WHERE attempt_id=$1`, `UPDATE job_attempts SET audit_snapshot='{}' WHERE id=$1`} {
		if _, err = db.ExecContext(ctx, query, first[0].AttemptID); err == nil {
			t.Fatalf("audit mutation accepted: %s", query)
		}
	}
	if _, err := store.RecordedHistoryJobs(ctx, plan.TargetDatabaseID, []contracts.JobID{job.ID}); err != nil {
		t.Fatal(err)
	}
	// Exact SQL literals and required metadata reach the audit log; credentials
	// and generic fields still pass through the standard redacting logger.
	found := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil {
			t.Fatal("invalid log")
		}
		if entry["event"] == "worker.attempt.result" || entry["event"] == "worker.retry.result" {
			found++
			for _, key := range []string{"migration_id", "revision_id", "version", "actor_id", "execution_id", "attempt_id", "status", "started_at", "finished_at", "migration_sql_snapshot"} {
				if _, ok := entry[key]; !ok {
					t.Fatalf("log missing %s: %s", key, line)
				}
			}
		}
	}
	if found != 4 || !strings.Contains(logs.String(), "immutable literal") {
		t.Fatalf("attempt logs %d", found)
	}
}

func TestPostgresAttemptPreflightDoesNotInventExecutedSQL(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)
	db, _ := openIsolatedPlatformTestDB(t, platformDSN, "attempt_preflight")
	target := openRealTargetTestDB(t, targetDSN)
	ctx := context.Background()
	plan := seedApprovedPlatformExecutionPlan(t, ctx, db, "preflight", 1, contracts.ModeNormal, contracts.DirectionApply, "SELECT 'never executed';", "SELECT 2;", "", contracts.BatchConfig{})
	store := jobs.NewPostgresJobStore(db)
	if _, err := store.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "preflight"}); err != nil {
		t.Fatal(err)
	}
	provider := newRealTargetConnProvider(target)
	provider.revision = 2
	worker, err := NewWorker(WorkerConfig{Queue: store, ConnProvider: provider})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := worker.ProcessOnce(ctx, "preflight-worker"); err != nil || !done {
		t.Fatalf("process %v %v", done, err)
	}
	rows, err := store.ListAttemptHistoryPage(ctx, plan.TargetDatabaseID, time.Time{}, "", 100, false)
	if err != nil || len(rows) != 1 || rows[0].ExecutedSQL != "" || rows[0].SQLCapture != "NOT_EXECUTED" || rows[0].Status != contracts.JobStatusFailed {
		t.Fatalf("preflight history %+v %v", rows, err)
	}
}
