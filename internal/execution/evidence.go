package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"if3110.local/db-platform/internal/contracts"
)

const commitHistoryPageSQL = `SELECT h.id,h.execution_id,h.job_id,h.request_id,h.migration_id,h.revision_id,h.version,h.direction,h.mode,h.executed_sql,h.plan_checksum,h.actor_id,h.head_before,h.head_after,h.reverts_execution_id,h.committed_at FROM if3110_platform.migration_history_v2 h WHERE ($1::timestamptz IS NULL OR (h.committed_at,'commit:' || h.id::text) > ($1::timestamptz,$2::text)) AND (NOT $3::boolean OR NOT EXISTS (SELECT 1 FROM if3110_platform.migration_history_v2 rollback JOIN if3110_platform.migration_history_v2 original ON original.execution_id=rollback.reverts_execution_id AND original.migration_id=rollback.migration_id WHERE rollback.direction='ROLLBACK' AND rollback.reverts_execution_id <> '' AND rollback.execution_id <> original.execution_id AND (rollback.execution_id=h.execution_id OR original.execution_id=h.execution_id))) ORDER BY h.committed_at,'commit:' || h.id::text LIMIT $4`

// TargetCommitEvidenceReader reads target metadata without initializing or mutating it.
type TargetCommitEvidenceReader struct {
	provider contracts.DatabaseProvider
}

func NewTargetCommitEvidenceReader(provider contracts.DatabaseProvider) (*TargetCommitEvidenceReader, error) {
	if provider == nil {
		return nil, errors.New("target evidence requires a database provider")
	}
	return &TargetCommitEvidenceReader{provider: provider}, nil
}

func (r *TargetCommitEvidenceReader) ActiveHead(ctx context.Context, databaseID contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	pool, err := r.provider.Pool(ctx, databaseID)
	if err != nil {
		return contracts.ActiveHeadState{}, err
	}
	return ReadActiveHead(ctx, pool)
}

func (r *TargetCommitEvidenceReader) ListCommitHistory(ctx context.Context, databaseID contracts.DatabaseID) ([]contracts.CommitHistoryEvent, error) {
	pool, err := r.provider.Pool(ctx, databaseID)
	if err != nil {
		return nil, err
	}
	rows, err := pool.QueryContext(ctx, `SELECT id,execution_id,job_id,request_id,migration_id,revision_id,version,direction,mode,executed_sql,plan_checksum,actor_id,head_before,head_after,reverts_execution_id,committed_at FROM if3110_platform.migration_history_v2 ORDER BY id`)
	if err != nil {
		if IsMissingTargetSchemaError(err) {
			return []contracts.CommitHistoryEvent{}, nil
		}
		return nil, fmt.Errorf("read target commit history: %w", err)
	}
	defer rows.Close()
	events := make([]contracts.CommitHistoryEvent, 0)
	for rows.Next() {
		var event contracts.CommitHistoryEvent
		var executionID, jobID, requestID, migrationID, revisionID, direction, mode, actorID, headBefore, headAfter, reverts string
		if err := rows.Scan(&event.ID, &executionID, &jobID, &requestID, &migrationID, &revisionID, &event.Version, &direction, &mode, &event.ExecutedSQL, &event.PlanChecksum, &actorID, &headBefore, &headAfter, &reverts, &event.CommittedAt); err != nil {
			return nil, fmt.Errorf("scan target commit history: %w", err)
		}
		event.ExecutionID = contracts.ExecutionID(executionID)
		event.JobID = contracts.JobID(jobID)
		event.RequestID = contracts.OperationRequestID(requestID)
		event.MigrationID = contracts.MigrationID(migrationID)
		event.RevisionID = contracts.RevisionID(revisionID)
		event.Direction = contracts.OperationDirection(direction)
		event.Mode = contracts.ExecutionMode(mode)
		event.ActorID = contracts.UserID(actorID)
		event.HeadBefore = contracts.ExecutionID(headBefore)
		event.HeadAfter = contracts.ExecutionID(headAfter)
		event.RevertsExecutionID = contracts.ExecutionID(reverts)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read target commit history: %w", err)
	}
	return events, nil
}

func (r *TargetCommitEvidenceReader) ListCommitHistoryPage(ctx context.Context, databaseID contracts.DatabaseID, afterTime time.Time, afterRecordID string, limit int, hideRollback bool) ([]contracts.CommitHistoryEvent, error) {
	if limit < 1 {
		return nil, errors.New("history page limit must be positive")
	}
	pool, err := r.provider.Pool(ctx, databaseID)
	if err != nil {
		return nil, err
	}
	var cursorTime any
	if !afterTime.IsZero() {
		cursorTime = afterTime
	}
	rows, err := pool.QueryContext(ctx, commitHistoryPageSQL, cursorTime, afterRecordID, hideRollback, limit)
	if err != nil {
		if IsMissingTargetSchemaError(err) {
			return []contracts.CommitHistoryEvent{}, nil
		}
		return nil, fmt.Errorf("read target commit history page: %w", err)
	}
	defer rows.Close()
	events := make([]contracts.CommitHistoryEvent, 0)
	for rows.Next() {
		var event contracts.CommitHistoryEvent
		var executionID, jobID, requestID, migrationID, revisionID, direction, mode, actorID, headBefore, headAfter, reverts string
		if err := rows.Scan(&event.ID, &executionID, &jobID, &requestID, &migrationID, &revisionID, &event.Version, &direction, &mode, &event.ExecutedSQL, &event.PlanChecksum, &actorID, &headBefore, &headAfter, &reverts, &event.CommittedAt); err != nil {
			return nil, fmt.Errorf("scan target commit history page: %w", err)
		}
		event.ExecutionID = contracts.ExecutionID(executionID)
		event.JobID = contracts.JobID(jobID)
		event.RequestID = contracts.OperationRequestID(requestID)
		event.MigrationID = contracts.MigrationID(migrationID)
		event.RevisionID = contracts.RevisionID(revisionID)
		event.Direction = contracts.OperationDirection(direction)
		event.Mode = contracts.ExecutionMode(mode)
		event.ActorID = contracts.UserID(actorID)
		event.HeadBefore = contracts.ExecutionID(headBefore)
		event.HeadAfter = contracts.ExecutionID(headAfter)
		event.RevertsExecutionID = contracts.ExecutionID(reverts)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read target commit history page: %w", err)
	}
	return events, nil
}

func (r *TargetCommitEvidenceReader) BatchProgress(ctx context.Context, databaseID contracts.DatabaseID, executionID contracts.ExecutionID) (contracts.BatchCheckpointState, error) {
	pool, err := r.provider.Pool(ctx, databaseID)
	if err != nil {
		return contracts.BatchCheckpointState{}, err
	}
	var state contracts.BatchCheckpointState
	var cursor int64
	err = pool.QueryRowContext(ctx, `SELECT execution_id,total_rows,committed_batches,committed_rows,last_cursor,compensated_batches,last_compensated_batch,updated_at FROM if3110_platform.batch_checkpoints WHERE execution_id=$1`, executionID).Scan(&state.ExecutionID, &state.TotalScopeRows, &state.CommittedBatches, &state.CommittedRows, &cursor, &state.CompensatedBatches, &state.LastCompensatedBatch, &state.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return contracts.BatchCheckpointState{}, nil
	}
	if err != nil {
		if IsMissingTargetSchemaError(err) {
			return contracts.BatchCheckpointState{}, nil
		}
		return contracts.BatchCheckpointState{}, fmt.Errorf("read target batch progress: %w", err)
	}
	state.LastCommittedCursor = fmt.Sprint(cursor)
	return state, nil
}

var _ contracts.CommitEvidenceReader = (*TargetCommitEvidenceReader)(nil)
var _ contracts.CommitHistoryPageReader = (*TargetCommitEvidenceReader)(nil)
