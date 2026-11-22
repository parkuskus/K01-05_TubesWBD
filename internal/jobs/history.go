package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/telemetry"
)

var _ contracts.AttemptHistoryReader = (*PostgresJobStore)(nil)

func (s *PostgresJobStore) logExpiredAttemptHistory(ctx context.Context, jobID contracts.JobID, at time.Time) {
	rows, err := s.db.QueryContext(ctx, `SELECT attempt_id, execution_id, snapshot, executed_sql, started_at
		FROM migration_attempt_history WHERE job_id=$1 AND finished_at=$2`, string(jobID), at)
	if err != nil {
		slog.ErrorContext(ctx, "worker.expired_attempt.audit_failed", "error", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var attemptID, executionID, query string
		var raw []byte
		var started time.Time
		if err := rows.Scan(&attemptID, &executionID, &raw, &query, &started); err != nil {
			slog.ErrorContext(ctx, "worker.expired_attempt.audit_failed", "error", err)
			return
		}
		var snapshot struct {
			DatabaseID string                  `json:"database_id"`
			ActorID    string                  `json:"actor_id"`
			Plan       contracts.ExecutionPlan `json:"plan"`
		}
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			slog.ErrorContext(ctx, "worker.expired_attempt.audit_failed", "error", err)
			return
		}
		fields := telemetry.Fields{JobID: string(jobID), AttemptID: attemptID, ExecutionID: executionID, DatabaseID: snapshot.DatabaseID, ActorID: snapshot.ActorID, MigrationID: string(snapshot.Plan.MigrationID), RevisionID: string(snapshot.Plan.RevisionID), Version: snapshot.Plan.Version, Direction: string(snapshot.Plan.Direction)}
		slog.WarnContext(telemetry.WithFields(ctx, fields), "worker.expired_attempt.result", "status", "UNKNOWN", "error_code", "LEASE_EXPIRED", "started_at", started, "finished_at", at, "migration_sql_snapshot", telemetry.MigrationSQLSnapshot(query))
	}
	if err := rows.Err(); err != nil {
		slog.ErrorContext(ctx, "worker.expired_attempt.audit_failed", "error", err)
	}
}

// RecordAttemptSQL persists the client dispatch before entering target SQL. The
// platform write survives target rollback. Failure to audit prevents dispatch.
func (s *PostgresJobStore) RecordAttemptSQL(ctx context.Context, jobID contracts.JobID, attemptID contracts.AttemptID, leaseToken, query string, args []any) error {
	parameters, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("encode attempt SQL parameters: %w", err)
	}
	if args == nil {
		parameters = []byte("[]")
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO migration_attempt_sql(attempt_id, query, parameters)
 SELECT a.id, $4, $5::jsonb FROM job_attempts a JOIN jobs j ON j.id=a.job_id
 WHERE a.id=$1 AND j.id=$2 AND j.lease_token=$3 AND j.status='RUNNING'
 AND a.finished_at IS NULL FOR UPDATE OF j, a`, string(attemptID), string(jobID), leaseToken, query, string(parameters))
	if err != nil {
		return fmt.Errorf("record attempt SQL dispatch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrLeaseMismatch
	}
	return nil
}

func (s *PostgresJobStore) ListAttemptHistoryPage(ctx context.Context, databaseID contracts.DatabaseID, after time.Time, recordID string, limit int, hide bool) ([]contracts.AttemptHistory, error) {
	if limit < 1 || limit > 101 {
		return nil, errors.New("invalid history page limit")
	}
	var cursor any
	if !after.IsZero() {
		cursor = after
	}
	rows, err := s.db.QueryContext(ctx, `SELECT h.attempt_id, h.job_id, h.execution_id, h.attempt_no,
 COALESCE(h.snapshot->>'request_id',''), COALESCE(h.snapshot->'plan'->>'MigrationID',''),
 COALESCE(h.snapshot->'plan'->>'RevisionID',''), COALESCE(h.snapshot->'plan'->>'Version',''),
 COALESCE(h.snapshot->>'actor_id',''), COALESCE(h.snapshot->>'direction',''),
 COALESCE(h.snapshot->>'mode',''), COALESCE(h.snapshot->'plan'->>'PlanChecksum',''),
 h.status, h.attempt_status, h.executed_sql, h.statements, h.sql_capture, h.legacy_sql,
 h.error_code, h.started_at, h.finished_at, h.reverts_execution_id
 FROM migration_attempt_history h WHERE h.database_id=$1
 AND ($2::timestamptz IS NULL OR (h.finished_at, 'attempt:' || h.attempt_id) > ($2::timestamptz, $3::text))
 AND (NOT $5::boolean OR h.status <> 'SUCCESS' OR NOT EXISTS (
   SELECT 1 FROM migration_attempt_history r
   WHERE r.database_id=h.database_id AND r.status='SUCCESS' AND r.snapshot->>'direction'='ROLLBACK' AND r.reverts_execution_id<>''
   AND ((r.reverts_execution_id=h.execution_id AND r.snapshot->'plan'->>'MigrationID'=h.snapshot->'plan'->>'MigrationID') OR r.execution_id=h.execution_id)
 ))
 ORDER BY h.finished_at, ('attempt:' || h.attempt_id) LIMIT $4`, string(databaseID), cursor, recordID, limit, hide)
	if err != nil {
		return nil, fmt.Errorf("query attempt history: %w", err)
	}
	defer rows.Close()
	items := make([]contracts.AttemptHistory, 0)
	for rows.Next() {
		var h contracts.AttemptHistory
		if err := rows.Scan(&h.AttemptID, &h.JobID, &h.ExecutionID, &h.AttemptNo, &h.RequestID, &h.MigrationID,
			&h.RevisionID, &h.Version, &h.ActorID, &h.Direction, &h.Mode, &h.PlanChecksum, &h.Status, &h.AttemptStatus,
			&h.ExecutedSQL, &h.Statements, &h.SQLCapture, &h.LegacySQL, &h.ErrorCode, &h.StartedAt, &h.FinishedAt, &h.RevertsExecutionID); err != nil {
			return nil, err
		}
		items = append(items, h)
	}
	return items, rows.Err()
}

func (s *PostgresJobStore) RecordedHistoryJobs(ctx context.Context, databaseID contracts.DatabaseID, ids []contracts.JobID) (map[contracts.JobID]bool, error) {
	values := make([]string, 0, len(ids))
	for _, id := range ids {
		values = append(values, string(id))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT job_id FROM migration_attempt_history
 WHERE database_id=$1 AND job_id=ANY($2::text[]) AND status='SUCCESS' AND sql_capture<>'LEGACY_UNVERIFIED'`, string(databaseID), values)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[contracts.JobID]bool)
	for rows.Next() {
		var id contracts.JobID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = true
	}
	return found, rows.Err()
}

// ImportedLegacyExecutions identifies baselines attested by M1 APPLIED rows.
// Their stored SQL is source text, not a captured M2 SQL dispatch. Include
// PREPARED mappings: target commit can precede the final platform marker.
func (s *PostgresJobStore) ImportedLegacyExecutions(ctx context.Context, databaseID contracts.DatabaseID, ids []contracts.ExecutionID) (map[contracts.ExecutionID]bool, error) {
	if len(ids) == 0 {
		return map[contracts.ExecutionID]bool{}, nil
	}
	values := make([]string, 0, len(ids))
	for _, id := range ids {
		values = append(values, string(id))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT legacy_execution_id FROM legacy_migration_map
 WHERE database_id=$1 AND legacy_status='APPLIED' AND legacy_execution_id=ANY($2::text[])`, string(databaseID), values)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[contracts.ExecutionID]bool)
	for rows.Next() {
		var id contracts.ExecutionID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = true
	}
	return found, rows.Err()
}
