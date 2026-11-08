package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/contracts"
)

func TestPostgresJobReaderScopesAndOrdersAttempts(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_PLATFORM_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_PLATFORM_DATABASE_URL not set; skipping live Postgres integration test")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	schema := fmt.Sprintf("test_jobs_reader_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	if _, err := db.ExecContext(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var timelineIndex string
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('job_attempts_timeline_idx')`).Scan(&timelineIndex); err != nil || timelineIndex == "" {
		t.Fatalf("job attempts timeline index missing: %q, %v", timelineIndex, err)
	}

	newJob := func(executionID, key string) Job {
		t.Helper()
		plan := sampleExecutionPlan()
		plan.ExecutionID = contracts.ExecutionID(executionID)
		plan.PlanChecksum = plan.ComputeChecksum()
		plan = seedApprovedQueueRequest(t, ctx, db, plan)
		job, err := NewPostgresJobStore(db).Publish(ctx, PublishInput{Plan: plan, IdempotencyKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	first := newJob("reader-exec-1", "reader-key-1")
	otherDatabase := newJob("reader-exec-2", "reader-key-2")
	started1 := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	started2 := started1
	for _, attempt := range []struct {
		id, jobID, executionID string
		no                     int
		startedAt              time.Time
	}{{"att-1", string(first.ID), string(first.ExecutionID), 1, started1}, {"att-2", string(first.ID), string(first.ExecutionID), 2, started2}, {"att-3", string(otherDatabase.ID), string(otherDatabase.ExecutionID), 1, started1}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO job_attempts(id,job_id,execution_id,attempt_no,worker_id,status,started_at) VALUES($1,$2,$3,$4,'worker','FAILED',$5)`, attempt.id, attempt.jobID, attempt.executionID, attempt.no, attempt.startedAt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `SET enable_seqscan=off`); err != nil {
		t.Fatal(err)
	}
	planRows, err := db.QueryContext(ctx, `EXPLAIN SELECT id FROM job_attempts WHERE (started_at,('attempt:' || id)) > ($1::timestamptz,$2::text) ORDER BY started_at,('attempt:' || id) LIMIT $3`, started1, "attempt:att-1", 51)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for planRows.Next() {
		var line string
		if err := planRows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
	}
	if err := planRows.Err(); err != nil {
		t.Fatal(err)
	}
	planRows.Close()
	if _, err := db.ExecContext(ctx, `RESET enable_seqscan`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "job_attempts_timeline_idx") {
		t.Fatalf("timeline EXPLAIN did not use keyset index: %s", plan.String())
	}

	reader := NewPostgresJobStore(db).AsContractReader()
	got, err := reader.GetJob(ctx, first.ID)
	if err != nil || got.JobID != first.ID || got.Status != contracts.JobStatusPending {
		t.Fatalf("GetJob() = %+v, %v", got, err)
	}
	if _, err := reader.GetJob(ctx, "missing"); err != ErrJobNotFound {
		t.Fatalf("GetJob(missing) = %v, want ErrJobNotFound", err)
	}
	jobAttempts, err := reader.ListJobAttempts(ctx, first.ID)
	if err != nil || len(jobAttempts) != 2 || jobAttempts[0].AttemptNo != 1 || jobAttempts[1].AttemptNo != 2 {
		t.Fatalf("ListJobAttempts() = %+v, %v", jobAttempts, err)
	}
	databaseAttempts, err := reader.ListDatabaseAttempts(ctx, first.DatabaseID)
	if err != nil || len(databaseAttempts) != 2 || databaseAttempts[0].AttemptNo != 2 || databaseAttempts[1].AttemptNo != 1 {
		t.Fatalf("ListDatabaseAttempts() = %+v, %v", databaseAttempts, err)
	}
	var pageReader contracts.DatabaseAttemptPageReader = NewPostgresJobStore(db)
	page, err := pageReader.ListDatabaseAttemptsPage(ctx, first.DatabaseID, started1, "attempt:att-1", 1)
	if err != nil || len(page) != 1 || page[0].AttemptID != "att-2" {
		t.Fatalf("ListDatabaseAttemptsPage() = %+v, %v; want only att-2", page, err)
	}
}
