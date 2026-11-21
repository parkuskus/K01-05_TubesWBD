package contracts

import (
	"context"
	"encoding/json"
	"time"
)

// AttemptHistory is a finalized audit snapshot, independent of mutable job state.
type AttemptHistory struct {
	AttemptID          AttemptID          `json:"attempt_id"`
	JobID              JobID              `json:"job_id"`
	ExecutionID        ExecutionID        `json:"execution_id"`
	AttemptNo          int                `json:"attempt_no"`
	RequestID          OperationRequestID `json:"request_id"`
	MigrationID        MigrationID        `json:"migration_id"`
	RevisionID         RevisionID         `json:"revision_id"`
	Version            string             `json:"version"`
	ActorID            UserID             `json:"actor_id"`
	Direction          OperationDirection `json:"direction"`
	Mode               ExecutionMode      `json:"mode"`
	PlanChecksum       string             `json:"plan_checksum"`
	Status             JobStatus          `json:"status"`
	AttemptStatus      AttemptStatus      `json:"attempt_status"`
	ExecutedSQL        string             `json:"executed_sql"`
	Statements         json.RawMessage    `json:"statements"`
	SQLCapture         string             `json:"sql_capture"`
	LegacySQL          string             `json:"legacy_sql,omitempty"`
	ErrorCode          string             `json:"error_code"`
	StartedAt          time.Time          `json:"started_at"`
	FinishedAt         time.Time          `json:"finished_at"`
	RevertsExecutionID ExecutionID        `json:"reverts_execution_id"`
}

type AttemptHistoryReader interface {
	ListAttemptHistoryPage(context.Context, DatabaseID, time.Time, string, int, bool) ([]AttemptHistory, error)
	// RecordedHistoryJobs identifies new audit successes represented by the attempt
	// stream, so a target commit proof does not become a duplicate history row.
	RecordedHistoryJobs(context.Context, DatabaseID, []JobID) (map[JobID]bool, error)
}
