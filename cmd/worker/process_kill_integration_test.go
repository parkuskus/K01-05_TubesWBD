package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/execution"
)

func TestPostgresWorkerProcessKilledAfterCommit(t *testing.T) {
	for _, tc := range []struct {
		name, condition string
		mode            contracts.ExecutionMode
		phase           execution.CommitPhase
		batchNo         int
	}{
		{"NORMAL", "NEW.status = 'SUCCESS'", contracts.ModeNormal, execution.CommitPhaseNormal, 0},
		{"BATCH_FINALIZE", "NEW.status = 'SUCCESS'", contracts.ModeBatch, execution.CommitPhaseFinalize, 0},
		{"BATCH_CHECKPOINT", "NEW.committed_batches = 1 AND OLD.committed_batches = 0", contracts.ModeBatch, execution.CommitPhaseBatchUp, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProcessFixture(t)
			job := f.publish(tc.mode, 1, "")
			// Block only the platform status/progress update, never target COMMIT.
			// This fixture trigger is not an application failpoint or migration.
			key := time.Now().UnixNano()
			conn, err := f.db.Conn(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(f.ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			release := func() {
				_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
				_ = conn.Close()
			}
			t.Cleanup(release)
			_, err = f.db.ExecContext(f.ctx, fmt.Sprintf(`
CREATE FUNCTION hold_process_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF %s THEN PERFORM pg_advisory_xact_lock(%d::bigint); END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER hold_process_completion BEFORE UPDATE OF status, committed_batches ON jobs
FOR EACH ROW EXECUTE FUNCTION hold_process_completion();`, tc.condition, key))
			if err != nil {
				t.Fatal(err)
			}
			first := f.startWorker("3")
			f.wait("durable target commit", func() (bool, error) {
				_, found, err := execution.LookupCommitProof(f.ctx, f.target, job.ExecutionID, tc.phase, tc.batchNo)
				return found, err
			})
			f.wait("worker blocked before queue acknowledgement", func() (bool, error) {
				var count int
				err := f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1 AND wait_event='advisory'`, f.name).Scan(&count)
				return count > 0, err
			})
			first.kill(t) // Actual OS process kill; no deferred shutdown/queue ACK.
			release()
			before, err := f.store.GetByID(f.ctx, job.ID)
			if err != nil || before.Status != contracts.JobStatusRunning {
				t.Fatalf("job should retain its pre-crash state: %+v, %v", before, err)
			}
			// Fast-forward lease expiry instead of waiting ten wall-clock seconds.
			if _, err := f.db.ExecContext(f.ctx, `UPDATE jobs SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, job.ID); err != nil {
				t.Fatal(err)
			}
			f.startWorker("3")
			f.assertCommitted(job, 1)
			attempts, err := f.store.ListJobAttempts(f.ctx, job.ID)
			if err != nil || len(attempts) != 2 || attempts[1].Status != contracts.AttemptStatusCommitted {
				t.Fatalf("expected expired attempt and reconciled attempt: %+v, %v", attempts, err)
			}
		})
	}
}
