package execution

import (
	"context"
	"strings"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type attemptSQLRecorder interface {
	RecordAttemptSQL(context.Context, contracts.JobID, contracts.AttemptID, string, string, []any) error
}

type attemptAuditKey struct{}
type attemptAudit struct {
	record    func(context.Context, string, []any) error
	queries   []string
	startedAt time.Time
}

func withAttemptAudit(ctx context.Context, queue JobQueue, claimed jobs.ClaimedJob) context.Context {
	recorder, ok := queue.(attemptSQLRecorder)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, attemptAuditKey{}, &attemptAudit{
		startedAt: claimed.Attempt.StartedAt,
		record: func(ctx context.Context, query string, args []any) error {
			return recorder.RecordAttemptSQL(ctx, claimed.Job.ID, claimed.Attempt.ID, claimed.Job.LeaseToken, query, args)
		},
	})
}

func recordSQLDispatch(ctx context.Context, query string, args []any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if audit, ok := ctx.Value(attemptAuditKey{}).(*attemptAudit); ok {
		if err := audit.record(ctx, query, args); err != nil {
			return err
		}
		audit.queries = append(audit.queries, query)
	}
	return nil
}

func attemptedSQL(ctx context.Context, fallback string) string {
	if audit, ok := ctx.Value(attemptAuditKey{}).(*attemptAudit); ok {
		return strings.Join(audit.queries, "\n\n")
	}
	return fallback
}

func attemptLogTimes(ctx context.Context, attempt jobs.JobAttempt) (time.Time, time.Time) {
	started := attempt.StartedAt
	if audit, ok := ctx.Value(attemptAuditKey{}).(*attemptAudit); ok && started.IsZero() {
		started = audit.startedAt
	}
	finished := time.Now().UTC()
	if attempt.FinishedAt != nil {
		finished = *attempt.FinishedAt
	}
	return started, finished
}
