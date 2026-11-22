package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type ExecutionJobs interface {
	contracts.AttemptHistoryReader
	ImportedLegacyExecutions(context.Context, contracts.DatabaseID, []contracts.ExecutionID) (map[contracts.ExecutionID]bool, error)
	FailedForwardOrigins(context.Context, contracts.DatabaseID, int64, contracts.ExecutionID) (map[string]contracts.ExecutionID, error)
	GetByID(context.Context, contracts.JobID) (jobs.Job, error)
	ListJobAttempts(context.Context, contracts.JobID) ([]contracts.JobAttemptSummary, error)
	ListDatabaseJobsPage(context.Context, contracts.DatabaseID, time.Time, contracts.JobID, int) ([]contracts.JobSummary, error)
}

type FilteredDatabaseJobsReader interface {
	ListDatabaseJobsPageFiltered(context.Context, contracts.DatabaseID, contracts.JobStatus, time.Time, contracts.JobID, int) ([]contracts.JobSummary, error)
}

type ExecutionEvidence interface {
	contracts.CommitHistoryPageReader
	ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error)
	RollbackOrigins(context.Context, contracts.DatabaseID, int64) (map[string]contracts.ExecutionID, error)
}

type executionHandler struct {
	jobs       ExecutionJobs
	evidence   ExecutionEvidence
	authorizer contracts.Authorizer
}

func NewExecutionHandler(store ExecutionJobs, evidence ExecutionEvidence, authorizer contracts.Authorizer, sessions Sessions) (http.Handler, error) {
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
	CommittedAt        *time.Time                   `json:"committed_at,omitempty"`
	RecordID           string                       `json:"record_id"`
	RecordKind         string                       `json:"record_kind"`
	EventTime          time.Time                    `json:"event_time"`
	AttemptID          contracts.AttemptID          `json:"attempt_id,omitempty"`
	AttemptNo          int                          `json:"attempt_no,omitempty"`
	Status             contracts.JobStatus          `json:"status"`
	AttemptStatus      contracts.AttemptStatus      `json:"attempt_status,omitempty"`
	SQLCapture         string                       `json:"sql_capture"`
	Statements         json.RawMessage              `json:"statements"`
	LegacySQL          string                       `json:"legacy_sql,omitempty"`
	ErrorCode          string                       `json:"error_code,omitempty"`
	StartedAt          *time.Time                   `json:"started_at,omitempty"`
	FinishedAt         *time.Time                   `json:"finished_at,omitempty"`
	PlanChecksum       string                       `json:"plan_checksum"`
	RequestID          contracts.OperationRequestID `json:"request_id"`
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
		if !validOpaqueID(parts[1]) || r.URL.RawQuery != "" {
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
				safe := safeJobAttempt(item)
				out = append(out, attemptJSON{item.AttemptID, item.JobID, item.ExecutionID, item.AttemptNo, item.Status, item.ExecutedSQL, safe.ErrorCode, safe.ErrorMessage, item.StartedAt, item.FinishedAt})
			}
			writeData(w, struct {
				Attempts []attemptJSON `json:"attempts"`
			}{out})
			return
		}
		summary := job.Summary()
		sanitizeJobSummary(&summary)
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
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || hasUnexpectedQuery(query, "cursor", "limit", "status") {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter query tidak didukung.")
			return
		}
		if len(query["cursor"]) > 1 || len(query["limit"]) > 1 || len(query["status"]) > 1 {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter query tidak didukung.")
			return
		}
		if len(query["cursor"]) == 1 && query.Get("cursor") == "" {
			WriteError(w, 400, "INVALID_REQUEST", "Cursor job tidak valid.")
			return
		}

		limit := 25
		if limitStr := query.Get("limit"); limitStr != "" {
			parsedLimit, err := strconv.Atoi(limitStr)
			if err != nil || parsedLimit < 1 || parsedLimit > 100 {
				WriteError(w, 400, "INVALID_REQUEST", "Parameter limit harus antara 1 dan 100.")
				return
			}
			limit = parsedLimit
		}

		statusFilter := contracts.JobStatus(query.Get("status"))
		if statusFilter != "" && !statusFilter.IsValid() {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter status tidak valid.")
			return
		}

		var cursor jobPageCursor
		if token := query.Get("cursor"); token != "" {
			data, err := base64.RawURLEncoding.DecodeString(token)
			if len(token) > 512 || err != nil || json.Unmarshal(data, &cursor) != nil || cursor.CreatedAt.IsZero() || !validOpaqueID(string(cursor.JobID)) {
				WriteError(w, 400, "INVALID_REQUEST", "Cursor job tidak valid.")
				return
			}
		}

		var items []contracts.JobSummary
		if filteredReader, ok := h.jobs.(FilteredDatabaseJobsReader); ok && statusFilter != "" {
			items, err = filteredReader.ListDatabaseJobsPageFiltered(r.Context(), id, statusFilter, cursor.CreatedAt, cursor.JobID, limit+1)
		} else {
			items, err = h.jobs.ListDatabaseJobsPage(r.Context(), id, cursor.CreatedAt, cursor.JobID, limit+1)
			if err == nil && statusFilter != "" {
				filtered := make([]contracts.JobSummary, 0, len(items))
				for _, it := range items {
					if it.Status == statusFilter {
						filtered = append(filtered, it)
					}
				}
				items = filtered
			}
		}
		if err != nil {
			h.fail(w, err)
			return
		}
		if items == nil {
			items = []contracts.JobSummary{}
		}
		var next *string
		if len(items) > limit {
			items = items[:limit]
			last := items[len(items)-1]
			data, _ := json.Marshal(jobPageCursor{last.CreatedAt, last.JobID})
			token := base64.RawURLEncoding.EncodeToString(data)
			next = &token
		}
		for i := range items {
			sanitizeJobSummary(&items[i])
			items[i].Capabilities = contracts.JobCapabilities{}
		}
		writeData(w, struct {
			Jobs       []contracts.JobSummary `json:"jobs"`
			NextCursor *string                `json:"next_cursor"`
		}{items, next})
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
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || hasUnexpectedQuery(query, "cursor", "hide_rollback", "limit") || len(query["cursor"]) > 1 || len(query["hide_rollback"]) > 1 || len(query["limit"]) > 1 || len(query["cursor"]) == 1 && query.Get("cursor") == "" {
		WriteError(w, 400, "INVALID_REQUEST", "Parameter history tidak valid.")
		return
	}
	limit := 50
	if limitStr := query.Get("limit"); limitStr != "" {
		parsedLimit, err := strconv.Atoi(limitStr)
		if err != nil || parsedLimit < 1 || parsedLimit > 100 {
			WriteError(w, 400, "INVALID_REQUEST", "Parameter history tidak valid.")
			return
		}
		limit = parsedLimit
	}
	hide, err := parseHideRollback(query.Get("hide_rollback"))
	if err != nil {
		WriteError(w, 400, "INVALID_REQUEST", "Parameter history tidak valid.")
		return
	}
	var cursor historyCursor
	if token := query.Get("cursor"); token != "" {
		cursor, err = decodeHistoryCursor(token)
		if err != nil {
			WriteError(w, 400, "INVALID_REQUEST", "Cursor history tidak valid.")
			return
		}
	}
	head, err := h.evidence.ActiveHead(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	origins, err := h.evidence.RollbackOrigins(r.Context(), id, head.Version+1)
	if err != nil {
		h.fail(w, err)
		return
	}
	failedOrigins := make(map[string]contracts.ExecutionID)
	if head.UnresolvedReason == "" {
		failedOrigins, err = h.jobs.FailedForwardOrigins(r.Context(), id, head.Version, "")
		if err != nil {
			h.fail(w, err)
			return
		}
	}
	attempts, err := h.jobs.ListAttemptHistoryPage(r.Context(), id, cursor.EventTime, cursor.RecordID, limit+1, hide)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]historyJSON, 0, len(attempts)+limit+1)
	for _, a := range attempts {
		out = append(out, historyJSON{
			RecordID: "attempt:" + string(a.AttemptID), RecordKind: "ATTEMPT", EventTime: a.FinishedAt,
			AttemptID: a.AttemptID, AttemptNo: a.AttemptNo, ExecutionID: a.ExecutionID, JobID: a.JobID,
			MigrationID: a.MigrationID, RevisionID: a.RevisionID, Version: a.Version, Direction: a.Direction,
			Mode: a.Mode, ExecutedSQL: a.ExecutedSQL, ActorID: a.ActorID, RevertsExecutionID: a.RevertsExecutionID,
			Status: a.Status, AttemptStatus: a.AttemptStatus, SQLCapture: a.SQLCapture, Statements: a.Statements,
			LegacySQL: a.LegacySQL, ErrorCode: safeAttemptErrorCode(a.ErrorCode), StartedAt: &a.StartedAt,
			FinishedAt: &a.FinishedAt, PlanChecksum: a.PlanChecksum, RequestID: a.RequestID,
		})
	}
	// Read legacy/unreconciled target commits in bounded pages. New finalized
	// successes are already in the attempt stream. Refill after deduplication,
	// otherwise a page of suppressed commits could hide later legacy records.
	commitCursor := cursor
	commitCount := 0
	for commitCount < limit+1 {
		events, err := h.evidence.ListCommitHistoryPage(r.Context(), id, commitCursor.EventTime, commitCursor.RecordID, limit+1, hide)
		if err != nil {
			h.fail(w, err)
			return
		}
		ids := make([]contracts.JobID, 0, len(events))
		executionIDs := make([]contracts.ExecutionID, 0, len(events))
		for _, e := range events {
			ids = append(ids, e.JobID)
			executionIDs = append(executionIDs, e.ExecutionID)
		}
		recorded, err := h.jobs.RecordedHistoryJobs(r.Context(), id, ids)
		if err != nil {
			h.fail(w, err)
			return
		}
		imported, err := h.jobs.ImportedLegacyExecutions(r.Context(), id, executionIDs)
		if err != nil {
			h.fail(w, err)
			return
		}
		for _, event := range events {
			if recorded[event.JobID] {
				continue
			}
			record := historyJSON{ExecutionID: event.ExecutionID, JobID: event.JobID, MigrationID: event.MigrationID,
				RevisionID: event.RevisionID, Version: strconv.FormatInt(event.Version, 10), Direction: event.Direction,
				Mode: event.Mode, ExecutedSQL: event.ExecutedSQL, ActorID: event.ActorID, RevertsExecutionID: event.RevertsExecutionID,
				CommittedAt: &event.CommittedAt, RecordID: "commit:" + strconv.FormatInt(event.ID, 10), RecordKind: "COMMIT",
				EventTime: event.CommittedAt, Status: contracts.JobStatusSuccess, SQLCapture: "COMMIT_PROOF", Statements: json.RawMessage(`[]`),
				PlanChecksum: event.PlanChecksum, RequestID: event.RequestID}
			if imported[event.ExecutionID] {
				record.SQLCapture = "LEGACY_UNVERIFIED"
				record.LegacySQL, record.ExecutedSQL = record.ExecutedSQL, ""
			}
			out = append(out, record)
			commitCount++
		}
		if len(events) < limit+1 {
			break
		}
		last := events[len(events)-1]
		// Once target commits pass the last candidate attempt, later commits
		// cannot enter this page. Avoid scanning the remaining ledger merely
		// to discard successes already represented by attempt audit records.
		if len(attempts) >= limit+1 && !last.CommittedAt.Before(attempts[limit].FinishedAt) {
			break
		}
		commitCursor = historyCursor{last.CommittedAt, "commit:" + strconv.FormatInt(last.ID, 10)}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EventTime.Equal(out[j].EventTime) {
			return out[i].RecordID < out[j].RecordID
		}
		return out[i].EventTime.Before(out[j].EventTime)
	})
	var next *string
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		data, _ := json.Marshal(historyCursor{last.EventTime, last.RecordID})
		token := base64.RawURLEncoding.EncodeToString(data)
		next = &token
	}
	writeData(w, struct {
		Events               []historyJSON                    `json:"events"`
		NextCursor           *string                          `json:"next_cursor"`
		ActiveHead           any                              `json:"active_head"`
		RollbackOrigins      map[string]contracts.ExecutionID `json:"rollback_origins"`
		FailedForwardOrigins map[string]contracts.ExecutionID `json:"failed_forward_origins"`
	}{out, next, struct {
		ExecutionID           contracts.ExecutionID `json:"execution_id"`
		MigrationID           contracts.MigrationID `json:"migration_id"`
		Version               int64                 `json:"version"`
		UnresolvedExecutionID contracts.ExecutionID `json:"unresolved_execution_id,omitempty"`
		UnresolvedReason      contracts.GateReason  `json:"unresolved_reason"`
	}{head.ExecutionID, head.MigrationID, head.Version, head.UnresolvedExecutionID, head.UnresolvedReason}, origins, failedOrigins})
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

type jobPageCursor struct {
	CreatedAt time.Time       `json:"created_at"`
	JobID     contracts.JobID `json:"job_id"`
}

func sanitizeJobSummary(job *contracts.JobSummary) {
	job.ErrorCode = safeAttemptErrorCode(job.ErrorCode)
	if job.ErrorMessage != "" {
		job.ErrorMessage = "Operasi gagal. Periksa detail attempt untuk statusnya."
	}
}
