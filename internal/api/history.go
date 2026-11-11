package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
)

const (
	historyRecordCommit  = "COMMIT"
	historyRecordAttempt = "ATTEMPT"
	historyPageSize      = 50
)

type historyRecord struct {
	RecordID           string                       `json:"record_id"`
	RecordKind         string                       `json:"record_kind"`
	EventTime          time.Time                    `json:"event_time"`
	ExecutionID        contracts.ExecutionID        `json:"execution_id"`
	JobID              contracts.JobID              `json:"job_id,omitempty"`
	RequestID          contracts.OperationRequestID `json:"request_id,omitempty"`
	MigrationID        contracts.MigrationID        `json:"migration_id,omitempty"`
	RevisionID         contracts.RevisionID         `json:"revision_id,omitempty"`
	Version            int64                        `json:"version,omitempty"`
	Direction          contracts.OperationDirection `json:"direction,omitempty"`
	ActorID            contracts.UserID             `json:"actor_id,omitempty"`
	RevertsExecutionID contracts.ExecutionID        `json:"reverts_execution_id,omitempty"`
	ExecutedSQL        string                       `json:"executed_sql,omitempty"`
	PlanChecksum       string                       `json:"plan_checksum,omitempty"`
	AttemptNo          int                          `json:"attempt_no,omitempty"`
	WorkerID           string                       `json:"worker_id,omitempty"`
	Status             string                       `json:"status,omitempty"`
	ErrorCode          string                       `json:"error_code,omitempty"`
	StartedAt          *time.Time                   `json:"started_at,omitempty"`
	FinishedAt         *time.Time                   `json:"finished_at,omitempty"`
}

type historyHandler struct {
	evidence   contracts.CommitHistoryPageReader
	reader     contracts.DatabaseAttemptPageReader
	authorizer contracts.Authorizer
}

func NewHistoryHandler(evidence contracts.CommitHistoryPageReader, reader contracts.DatabaseAttemptPageReader, authorizer contracts.Authorizer, sessions Sessions) (http.Handler, error) {
	if evidence == nil || reader == nil || authorizer == nil || sessions == nil {
		return nil, errors.New("history API requires evidence, reader, authorizer, and sessions")
	}
	h := &historyHandler{evidence: evidence, reader: reader, authorizer: authorizer}
	return sessions.RequireSessionWithError(http.HandlerFunc(h.serve), func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(err, auth.ErrUnauthenticated) {
			WriteError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
			return
		}
		WriteError(w, http.StatusServiceUnavailable, "AUTH_UNAVAILABLE", "Layanan login sementara tidak tersedia.")
	}), nil
}

func (h *historyHandler) serve(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.CurrentUser(r)
	if !ok || actor == "" {
		WriteError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	databaseID := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/v1/databases/"))
	databaseID = strings.TrimSuffix(databaseID, "/history")
	if !validID(databaseID) {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "ID database tidak valid.")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || hasUnexpectedQuery(query, "hide_rollback", "cursor") {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Parameter query tidak valid.")
		return
	}
	hideValues, cursorValues := query["hide_rollback"], query["cursor"]
	if len(hideValues) > 1 || len(cursorValues) > 1 {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Parameter query tidak valid.")
		return
	}
	if len(cursorValues) == 1 && cursorValues[0] == "" {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Cursor history tidak valid.")
		return
	}
	hideValue, cursorToken := "", ""
	if len(hideValues) == 1 {
		hideValue = hideValues[0]
	}
	if len(cursorValues) == 1 {
		cursorToken = cursorValues[0]
	}
	hideRollback, err := parseHideRollback(hideValue)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Nilai hide_rollback harus true atau false.")
		return
	}
	if err := h.authorizer.RequireDatabaseAccess(r.Context(), actor, contracts.DatabaseID(databaseID), contracts.ActionViewMigrationHistory); err != nil {
		if errors.Is(err, contracts.ErrForbidden) {
			WriteError(w, http.StatusForbidden, "FORBIDDEN", "Akses ditolak.")
			return
		}
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan history sementara tidak tersedia.")
		return
	}
	var cursor historyCursor
	if cursorToken != "" {
		cursor, err = decodeHistoryCursor(cursorToken)
		if err != nil {
			WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Cursor history tidak valid.")
			return
		}
	}
	commits, err := h.evidence.ListCommitHistoryPage(r.Context(), contracts.DatabaseID(databaseID), cursor.EventTime, cursor.RecordID, historyPageSize+1, hideRollback)
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan history sementara tidak tersedia.")
		return
	}
	attempts, err := h.reader.ListDatabaseAttemptsPage(r.Context(), contracts.DatabaseID(databaseID), cursor.EventTime, cursor.RecordID, historyPageSize+1)
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan history sementara tidak tersedia.")
		return
	}
	items, nextCursor, err := mergeHistoryPage(projectHistory(commits, attempts, false))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Cursor history tidak valid.")
		return
	}
	writeData(w, struct {
		Records    []historyRecord `json:"records"`
		NextCursor string          `json:"next_cursor"`
	}{items, nextCursor})
}

func hasUnexpectedQuery(query url.Values, allowed ...string) bool {
	for key := range query {
		found := false
		for _, a := range allowed {
			if key == a {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

func projectHistory(commits []contracts.CommitHistoryEvent, attempts []contracts.JobAttemptSummary, hideRollback bool) []historyRecord {
	hidden := make(map[contracts.ExecutionID]struct{})
	if hideRollback {
		byExecution := make(map[contracts.ExecutionID]contracts.CommitHistoryEvent, len(commits))
		for _, event := range commits {
			byExecution[event.ExecutionID] = event
		}
		for _, event := range commits {
			if event.Direction != contracts.DirectionRollback || event.RevertsExecutionID == "" {
				continue
			}
			original, ok := byExecution[event.RevertsExecutionID]
			if ok && original.MigrationID == event.MigrationID && original.ExecutionID != event.ExecutionID {
				hidden[event.ExecutionID] = struct{}{}
				hidden[original.ExecutionID] = struct{}{}
			}
		}
	}

	records := make([]historyRecord, 0, len(commits)+len(attempts))
	for _, event := range commits {
		if _, ok := hidden[event.ExecutionID]; ok {
			continue
		}
		records = append(records, historyRecord{
			RecordID: "commit:" + strconv.FormatInt(event.ID, 10), RecordKind: historyRecordCommit,
			EventTime: event.CommittedAt, ExecutionID: event.ExecutionID, JobID: event.JobID,
			RequestID: event.RequestID, MigrationID: event.MigrationID, RevisionID: event.RevisionID,
			Version: event.Version, Direction: event.Direction, ActorID: event.ActorID,
			RevertsExecutionID: event.RevertsExecutionID, ExecutedSQL: event.ExecutedSQL,
			PlanChecksum: event.PlanChecksum,
		})
	}
	for _, attempt := range attempts {
		record := historyRecord{
			RecordID: "attempt:" + string(attempt.AttemptID), RecordKind: historyRecordAttempt,
			EventTime: attempt.StartedAt, ExecutionID: attempt.ExecutionID, JobID: attempt.JobID,
			AttemptNo: attempt.AttemptNo, WorkerID: attempt.WorkerID, Status: string(attempt.Status),
			ErrorCode: safeAttemptErrorCode(attempt.ErrorCode), StartedAt: &attempt.StartedAt, FinishedAt: attempt.FinishedAt,
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].EventTime.Equal(records[j].EventTime) {
			return records[i].RecordID < records[j].RecordID
		}
		return records[i].EventTime.Before(records[j].EventTime)
	})
	return records
}

func safeAttemptErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) > 64 {
		return "EXECUTION_FAILED"
	}
	for _, r := range code {
		if !(r == '_' || r == '-' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "EXECUTION_FAILED"
		}
	}
	return code
}

type historyCursor struct {
	EventTime time.Time `json:"event_time"`
	RecordID  string    `json:"record_id"`
}

func decodeHistoryCursor(encoded string) (historyCursor, error) {
	var cursor historyCursor
	if len(encoded) > 512 {
		return historyCursor{}, errors.New("invalid history cursor")
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.EventTime.IsZero() || !validHistoryRecordID(cursor.RecordID) {
		return historyCursor{}, errors.New("invalid history cursor")
	}
	return cursor, nil
}

func validHistoryRecordID(recordID string) bool {
	if strings.HasPrefix(recordID, "commit:") {
		return validID(strings.TrimPrefix(recordID, "commit:"))
	}
	if strings.HasPrefix(recordID, "attempt:") {
		return validOpaqueID(strings.TrimPrefix(recordID, "attempt:"))
	}
	return false
}

func mergeHistoryPage(records []historyRecord) ([]historyRecord, string, error) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].EventTime.Equal(records[j].EventTime) {
			return records[i].RecordID < records[j].RecordID
		}
		return records[i].EventTime.Before(records[j].EventTime)
	})
	if len(records) <= historyPageSize {
		return records, "", nil
	}
	page := records[:historyPageSize]
	cursor, err := json.Marshal(historyCursor{EventTime: page[len(page)-1].EventTime, RecordID: page[len(page)-1].RecordID})
	if err != nil {
		return nil, "", fmt.Errorf("encode history cursor: %w", err)
	}
	return page, base64.RawURLEncoding.EncodeToString(cursor), nil
}

func parseHideRollback(value string) (bool, error) {
	if value == "" || value == "false" {
		return false, nil
	}
	if value == "true" {
		return true, nil
	}
	return false, fmt.Errorf("invalid hide_rollback")
}
