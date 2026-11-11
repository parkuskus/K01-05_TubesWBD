package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
)

type ExecutionJobs interface {
	GetByID(context.Context, contracts.JobID) (jobs.Job, error)
	ListJobAttempts(context.Context, contracts.JobID) ([]contracts.JobAttemptSummary, error)
	ListDatabaseJobs(context.Context, contracts.DatabaseID) ([]contracts.JobSummary, error)
}

type executionHandler struct {
	jobs       ExecutionJobs
	evidence   contracts.CommitEvidenceReader
	authorizer contracts.Authorizer
}

func NewExecutionHandler(store ExecutionJobs, evidence contracts.CommitEvidenceReader, authorizer contracts.Authorizer, sessions Sessions) (http.Handler, error) {
	if store == nil || evidence == nil || authorizer == nil || sessions == nil {
		return nil, errors.New("execution API requires readers, authorizer, and sessions")
	}
	h := &executionHandler{store, evidence, authorizer}
	return sessions.RequireSessionWithError(http.HandlerFunc(h.serve), func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(err, auth.ErrUnauthenticated) {
			WriteError(w, 401, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
			return
		}
		WriteError(w, 503, "AUTH_UNAVAILABLE", "Layanan login sementara tidak tersedia.")
	}), nil
}

type attemptJSON struct {
	AttemptID    contracts.AttemptID     `json:"attempt_id"`
	JobID        contracts.JobID         `json:"job_id"`
	ExecutionID  contracts.ExecutionID   `json:"execution_id"`
	AttemptNo    int                     `json:"attempt_no"`
	Status       contracts.AttemptStatus `json:"status"`
	ExecutedSQL  string                  `json:"executed_sql"`
	ErrorCode    string                  `json:"error_code"`
	ErrorMessage string                  `json:"error_message"`
	StartedAt    time.Time               `json:"started_at"`
	FinishedAt   *time.Time              `json:"finished_at"`
}

type historyJSON struct {
	ExecutionID        contracts.ExecutionID        `json:"execution_id"`
	JobID              contracts.JobID              `json:"job_id"`
	MigrationID        contracts.MigrationID        `json:"migration_id"`
	RevisionID         contracts.RevisionID         `json:"revision_id"`
	Version            string                       `json:"version"`
	Direction          contracts.OperationDirection `json:"direction"`
	Mode               contracts.ExecutionMode      `json:"mode"`
	ExecutedSQL        string                       `json:"executed_sql"`
	ActorID            contracts.UserID             `json:"actor_id"`
	RevertsExecutionID contracts.ExecutionID        `json:"reverts_execution_id"`
	CommittedAt        time.Time                    `json:"committed_at"`
}

func (h *executionHandler) serve(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.CurrentUser(r)
	if !ok || actor == "" {
		WriteError(w, 401, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	jobRoute := len(parts) == 2 && parts[0] == "jobs" || len(parts) == 3 && parts[0] == "jobs" && parts[2] == "attempts"
	databaseRoute := len(parts) == 3 && parts[0] == "databases" && (parts[2] == "history" || parts[2] == "jobs") && validID(parts[1])
	if !jobRoute && !databaseRoute {
		WriteError(w, 404, "NOT_FOUND", "Endpoint tidak ditemukan.")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if jobRoute {
		if parts[1] == "" || len(parts[1]) > 128 || r.URL.RawQuery != "" {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter job tidak valid.")
			return
		}
		job, err := h.jobs.GetByID(r.Context(), contracts.JobID(parts[1]))
		if err != nil {
			h.fail(w, err)
			return
		}
		if err := h.authorizer.RequireDatabaseAccess(r.Context(), actor, job.DatabaseID, contracts.ActionViewMigrationHistory); err != nil {
			h.fail(w, err)
			return
		}
		if len(parts) == 3 {
			items, err := h.jobs.ListJobAttempts(r.Context(), job.ID)
			if err != nil {
				h.fail(w, err)
				return
			}
			out := make([]attemptJSON, 0, len(items))
			for _, item := range items {
				out = append(out, attemptJSON{item.AttemptID, item.JobID, item.ExecutionID, item.AttemptNo, item.Status, item.ExecutedSQL, item.ErrorCode, item.ErrorMessage, item.StartedAt, item.FinishedAt})
			}
			writeData(w, struct {
				Attempts []attemptJSON `json:"attempts"`
			}{out})
			return
		}
		summary := job.Summary()
		canEdit, err := h.canEdit(r.Context(), actor, job.DatabaseID)
		if err != nil {
			h.fail(w, err)
			return
		}
		origin := job.ExecutionID
		if job.Direction == contracts.DirectionResume || job.Direction == contracts.DirectionCompensate || (job.Direction == contracts.DirectionRollback && job.Mode == contracts.ModeBatch) {
			origin = job.Plan.OriginExecutionID
		}
		if !canEdit {
			summary.Capabilities = contracts.JobCapabilities{}
		} else if summary.Capabilities.RequestResume || summary.Capabilities.RequestCompensation {
			head, err := h.evidence.ActiveHead(r.Context(), job.DatabaseID)
			if err != nil || head.UnresolvedExecutionID != origin || (head.UnresolvedReason != contracts.GateReasonPartial && head.UnresolvedReason != contracts.GateReasonPartiallyReverted) {
				summary.Capabilities = contracts.JobCapabilities{}
			} else if head.UnresolvedReason == contracts.GateReasonPartiallyReverted {
				summary.Capabilities.RequestResume = false
			}
		}
		revisionParts := strings.Split(string(job.Plan.RevisionID), ":")
		revision, _ := strconv.Atoi(revisionParts[len(revisionParts)-1])
		writeData(w, struct {
			Job any `json:"job"`
		}{struct {
			contracts.JobSummary
			MigrationID       contracts.MigrationID `json:"migration_id"`
			Revision          int                   `json:"revision"`
			ExpectedHead      contracts.ExecutionID `json:"expected_head"`
			OriginExecutionID contracts.ExecutionID `json:"origin_execution_id"`
		}{summary, job.Plan.MigrationID, revision, job.Plan.ExpectedActiveHead, origin}})
		return
	}
	id := contracts.DatabaseID(parts[1])
	if err := h.authorizer.RequireDatabaseAccess(r.Context(), actor, id, contracts.ActionViewMigrationHistory); err != nil {
		h.fail(w, err)
		return
	}
	if parts[2] == "jobs" {
		if r.URL.RawQuery != "" {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter query tidak didukung.")
			return
		}
		items, err := h.jobs.ListDatabaseJobs(r.Context(), id)
		if err != nil {
			h.fail(w, err)
			return
		}
		if items == nil {
			items = []contracts.JobSummary{}
		}
		for i := range items {
			items[i].Capabilities = contracts.JobCapabilities{}
		}
		writeData(w, struct {
			Jobs []contracts.JobSummary `json:"jobs"`
		}{items})
		return
	}
	h.history(w, r, id)
}

func (h *executionHandler) canEdit(ctx context.Context, actor contracts.UserID, id contracts.DatabaseID) (bool, error) {
	err := h.authorizer.RequireDatabaseAccess(ctx, actor, id, contracts.ActionCreateMigration)
	if errors.Is(err, contracts.ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}

func (h *executionHandler) history(w http.ResponseWriter, r *http.Request, id contracts.DatabaseID) {
	query, err := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	if r.URL.Query().Get("cursor") == "" {
		query, err = 0, nil
	}
	hide := r.URL.Query().Get("hide_rollback")
	for name, values := range r.URL.Query() {
		if (name != "cursor" && name != "hide_rollback") || len(values) != 1 {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter history tidak valid.")
			return
		}
	}
	if err != nil || query < 0 || hide != "" && hide != "true" && hide != "false" {
		WriteError(w, 400, "INVALID_REQUEST", "Parameter history tidak valid.")
		return
	}
	head, err := h.evidence.ActiveHead(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	events, err := h.evidence.ListCommitHistory(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	origins := make(map[string]contracts.ExecutionID)
	for _, event := range events {
		if event.Direction == contracts.DirectionRollback && event.RevertsExecutionID != "" {
			origins[string(event.MigrationID)] = event.RevertsExecutionID
		}
	}
	if hide == "true" {
		events = execution.FilterHideRollbacks(events)
	}
	out := make([]historyJSON, 0)
	var next *string
	var last int64
	for _, event := range events {
		if event.ID <= query {
			continue
		}
		if len(out) == 50 {
			cursor := strconv.FormatInt(last, 10)
			next = &cursor
			break
		}
		out = append(out, historyJSON{event.ExecutionID, event.JobID, event.MigrationID, event.RevisionID, strconv.FormatInt(event.Version, 10), event.Direction, event.Mode, event.ExecutedSQL, event.ActorID, event.RevertsExecutionID, event.CommittedAt})
		last = event.ID
	}
	writeData(w, struct {
		Events          []historyJSON                    `json:"events"`
		NextCursor      *string                          `json:"next_cursor"`
		ActiveHead      any                              `json:"active_head"`
		RollbackOrigins map[string]contracts.ExecutionID `json:"rollback_origins"`
	}{out, next, struct {
		ExecutionID           contracts.ExecutionID `json:"execution_id"`
		MigrationID           contracts.MigrationID `json:"migration_id"`
		Version               int64                 `json:"version"`
		UnresolvedExecutionID contracts.ExecutionID `json:"unresolved_execution_id,omitempty"`
		UnresolvedReason      contracts.GateReason  `json:"unresolved_reason"`
	}{head.ExecutionID, head.MigrationID, head.Version, head.UnresolvedExecutionID, head.UnresolvedReason}, origins})
}

func (h *executionHandler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, contracts.ErrForbidden):
		WriteError(w, 403, "FORBIDDEN", "Akses ditolak.")
	case errors.Is(err, jobs.ErrJobNotFound):
		WriteError(w, 404, "NOT_FOUND", "Job tidak ditemukan.")
	default:
		WriteError(w, 503, "SERVICE_UNAVAILABLE", "Layanan sementara tidak tersedia.")
	}
}
