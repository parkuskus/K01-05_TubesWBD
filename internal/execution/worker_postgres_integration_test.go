package execution

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type multiTargetTestProvider map[contracts.DatabaseID]*sql.DB

func (p multiTargetTestProvider) AcquireExecutorConn(ctx context.Context, id contracts.DatabaseID) (*sql.Conn, int64, error) {
	db := p[id]
	if db == nil {
		return nil, 0, fmt.Errorf("unknown fixture target %s", id)
	}
	conn, err := db.Conn(ctx)
	return conn, 1, err
}

func TestPostgresWorkersOnDifferentTargetsOverlap(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)
	secondDSN := os.Getenv("TARGET_TEST_DATABASE_B_URL")
	if secondDSN == "" {
		t.Skip("TARGET_TEST_DATABASE_B_URL required for two-target PostgreSQL test")
	}
	platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "parallel_targets")
	targets := []*sql.DB{openRealTargetTestDB(t, targetDSN), openRealTargetTestDB(t, secondDSN)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var names [2]string
	for i, target := range targets {
		if err := target.QueryRowContext(ctx, `SELECT current_database()`).Scan(&names[i]); err != nil {
			t.Fatal(err)
		}
	}
	if names[0] == names[1] {
		t.Fatal("two-target fixture must use different physical databases")
	}
	store := jobs.NewPostgresJobStore(platformDB)
	provider := multiTargetTestProvider{}
	var published []jobs.Job
	for i, target := range targets {
		if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = target.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
		})
		plan := seedApprovedPlatformExecutionPlan(t, ctx, platformDB, contracts.DatabaseID(fmt.Sprintf("parallel-%d", i)), 1,
			contracts.ModeNormal, contracts.DirectionApply, "SELECT 1;", "SELECT 2;", "", contracts.BatchConfig{})
		job, err := store.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: fmt.Sprintf("parallel-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		published = append(published, job)
		provider[plan.TargetDatabaseID] = target
	}
	entered := make(chan contracts.DatabaseID, 2)
	release := make(chan struct{})
	executor := PlanExecutorFunc(func(ctx context.Context, env ExecutionEnv) (ExecutionResult, error) {
		// ProcessOnce has acquired a real target session lock before this seam.
		entered <- env.Claimed.Job.DatabaseID
		select {
		case <-release:
			return NewOrdinaryExecutor().Execute(ctx, env)
		case <-ctx.Done():
			return ExecutionResult{}, ctx.Err()
		}
	})
	done := make(chan error, 2)
	remaining := 0
	seen := map[contracts.DatabaseID]bool{}
	// On any assertion failure, stop workers before test DB cleanup.
	defer func() {
		cancel()
		for remaining > 0 {
			<-done
			remaining--
		}
	}()
	for i := 0; i < 2; i++ {
		worker, err := NewWorker(WorkerConfig{Queue: store, ConnProvider: provider, HeadReader: TargetHeadReader{}, Executor: executor})
		if err != nil {
			t.Fatal(err)
		}
		remaining++
		go func() {
			processed, err := worker.ProcessOnce(ctx, fmt.Sprintf("parallel-worker-%d", i))
			if err == nil && !processed {
				err = fmt.Errorf("worker %d did not claim its fixture job", i)
			}
			done <- err
		}()
		// Wait for claim to commit before starting the next worker, while the
		// first worker still holds its target lock and cannot complete.
		select {
		case id := <-entered:
			if seen[id] {
				t.Fatalf("both workers entered the same target: %s", id)
			}
			seen[id] = true
		case <-ctx.Done():
			t.Fatal("workers did not overlap while holding locks on two real targets")
		}
	}
	close(release)
	for remaining > 0 {
		select {
		case err := <-done:
			remaining--
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, job := range published {
		got, err := store.GetByID(ctx, job.ID)
		if err != nil || got.Status != contracts.JobStatusSuccess {
			t.Fatalf("parallel job status = %+v, %v", got, err)
		}
		head, err := ReadActiveHead(ctx, provider[job.DatabaseID])
		if err != nil || head.ExecutionID != job.ExecutionID {
			t.Fatalf("parallel target head = %+v, %v", head, err)
		}
	}
}

func TestPostgresExpiredLeaseStillRespectsLiveTargetSession(t *testing.T) {
	platformDSN, targetDSN := getTestDatabaseDSNs(t)
	platformDB, _ := openIsolatedPlatformTestDB(t, platformDSN, "live_session")
	target := openRealTargetTestDB(t, targetDSN)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = target.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
	})
	store := jobs.NewPostgresJobStore(platformDB)
	plan := seedApprovedPlatformExecutionPlan(t, ctx, platformDB, "live-session", 1,
		contracts.ModeNormal, contracts.DirectionApply, "SELECT 1;", "SELECT 2;", "", contracts.BatchConfig{})
	job, err := store.Publish(ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "live-session"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNextDue(ctx, "old-worker", time.Minute); err != nil {
		t.Fatal(err)
	}
	conn, err := target.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireTargetSessionLock(ctx, conn)
	if err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	defer lock.Release(context.Background())
	if _, err := platformDB.ExecContext(ctx, `UPDATE jobs SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{Queue: store, ConnProvider: newRealTargetConnProvider(target), HeadReader: TargetHeadReader{}, Executor: NewOrdinaryExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := worker.ProcessOnce(ctx, "replacement-worker"); err != nil || !processed {
		t.Fatalf("reclaim expired lease: processed=%t err=%v", processed, err)
	}
	blocked, err := store.GetByID(ctx, job.ID)
	if err != nil || blocked.Status != contracts.JobStatusRetryWait || blocked.LastErrorCode != "TARGET_LOCK_BUSY" {
		t.Fatalf("live session must block reclaimed job: %+v, %v", blocked, err)
	}
	if head, err := ReadActiveHead(ctx, target); err != nil || head.ExecutionID != "" {
		t.Fatalf("reclaimed worker executed while old session held lock: %+v, %v", head, err)
	}
	if err := lock.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := platformDB.ExecContext(ctx, `UPDATE jobs SET available_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	if processed, err := worker.ProcessOnce(ctx, "replacement-worker"); err != nil || !processed {
		t.Fatalf("execute after old session ends: processed=%t err=%v", processed, err)
	}
	finished, err := store.GetByID(ctx, job.ID)
	if err != nil || finished.Status != contracts.JobStatusSuccess {
		t.Fatalf("replacement job after unlock = %+v, %v", finished, err)
	}
	var proofs, events int
	if err := target.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.execution_commits WHERE execution_id=$1`, plan.ExecutionID).Scan(&proofs); err != nil {
		t.Fatal(err)
	}
	if err := target.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.migration_history_v2 WHERE execution_id=$1`, plan.ExecutionID).Scan(&events); err != nil || proofs != 1 || events != 1 {
		t.Fatalf("expected one commit/history after reclaim: proof=%d history=%d err=%v", proofs, events, err)
	}
}
