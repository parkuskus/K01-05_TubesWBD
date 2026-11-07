package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
)

func TestProjectHistoryHidesOnlyExactSuccessfulRollbackPairs(t *testing.T) {
	commits := []contracts.CommitHistoryEvent{
		{ID: 1, ExecutionID: "E1", MigrationID: "A", Direction: contracts.DirectionApply},
		{ID: 2, ExecutionID: "E2", MigrationID: "B", Direction: contracts.DirectionApply},
		{ID: 3, ExecutionID: "E3", MigrationID: "B", Direction: contracts.DirectionRollback, RevertsExecutionID: "E2"},
		{ID: 4, ExecutionID: "E4", MigrationID: "B", Direction: contracts.DirectionForward},
		{ID: 5, ExecutionID: "E5", MigrationID: "C", Direction: contracts.DirectionApply},
		{ID: 6, ExecutionID: "E6", MigrationID: "other", Direction: contracts.DirectionRollback, RevertsExecutionID: "E2"},
	}
	attempts := []contracts.JobAttemptSummary{
		{AttemptID: "failed-rollback", ExecutionID: "E6", JobID: "job-failed", Status: contracts.AttemptStatusFailed},
		{AttemptID: "partial", ExecutionID: "E7", JobID: "job-partial", Status: contracts.AttemptStatusUnknown},
	}
	got := projectHistory(commits, attempts, true)
	var ids []string
	for _, record := range got {
		if record.RecordKind == historyRecordCommit {
			ids = append(ids, string(record.ExecutionID))
		}
	}
	if want := []string{"E1", "E4", "E5", "E6"}; !equalStrings(ids, want) {
		t.Fatalf("visible commit IDs = %v, want %v", ids, want)
	}
	if len(got) != 6 {
		t.Fatalf("record count = %d, want 6 (4 commits + 2 attempts)", len(got))
	}
	for _, record := range got {
		if record.RecordKind == historyRecordAttempt && record.ExecutedSQL != "" {
			t.Fatalf("attempt leaked SQL: %+v", record)
		}
	}
}

type historyEvidenceFixture struct {
	events []contracts.CommitHistoryEvent
	err    error
}

func (f *historyEvidenceFixture) ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	return contracts.ActiveHeadState{}, f.err
}
func (f *historyEvidenceFixture) ListCommitHistory(context.Context, contracts.DatabaseID) ([]contracts.CommitHistoryEvent, error) {
	return f.events, f.err
}
func (f *historyEvidenceFixture) BatchProgress(context.Context, contracts.DatabaseID, contracts.ExecutionID) (contracts.BatchCheckpointState, error) {
	return contracts.BatchCheckpointState{}, f.err
}

func TestHistoryAPIProjectsCommitsAndAttemptsAndAppliesHideRollback(t *testing.T) {
	now := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	reader := &jobReaderFixture{attempts: []contracts.JobAttemptSummary{{AttemptID: "failed", JobID: "job-1", ExecutionID: "failed-exec", Status: contracts.AttemptStatusFailed, ErrorCode: "XX000", ErrorMessage: "password=secret", StartedAt: now}}}
	evidence := &historyEvidenceFixture{events: []contracts.CommitHistoryEvent{
		{ID: 1, ExecutionID: "apply", MigrationID: "1", Direction: contracts.DirectionApply, CommittedAt: now},
		{ID: 2, ExecutionID: "rollback", MigrationID: "1", Direction: contracts.DirectionRollback, RevertsExecutionID: "apply", CommittedAt: now.Add(time.Second)},
	}}
	authorizer := &apiAccessFixture{}
	h, err := NewHistoryHandler(evidence, reader, authorizer, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history?hide_rollback=true", nil))
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, `"execution_id":"apply"`) || strings.Contains(body, `"execution_id":"rollback"`) || !strings.Contains(body, `"record_kind":"ATTEMPT"`) || !strings.Contains(body, `"execution_id":"failed-exec"`) || strings.Contains(body, "password=secret") {
		t.Fatalf("status=%d body=%s", w.Code, body)
	}
	if authorizer.action != contracts.ActionViewMigrationHistory || reader.calls[len(reader.calls)-1] != "database-attempts" {
		t.Fatalf("unexpected access/data calls: action=%v calls=%v", authorizer.action, reader.calls)
	}
}

func TestHistoryAPIRejectsInvalidQueryAndEnforcesTargetAccess(t *testing.T) {
	h, err := NewHistoryHandler(&historyEvidenceFixture{}, &jobReaderFixture{}, &apiAccessFixture{}, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history?hide_rollback=perhaps", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid query status=%d body=%s", w.Code, w.Body.String())
	}
	h, err = NewHistoryHandler(&historyEvidenceFixture{}, &jobReaderFixture{}, &apiAccessFixture{}, &testSessions{})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous history status=%d body=%s", w.Code, w.Body.String())
	}
	authorizer := &apiAccessFixture{err: contracts.ErrForbidden}
	h, err = NewHistoryHandler(&historyEvidenceFixture{}, &jobReaderFixture{}, authorizer, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("forbidden history status=%d body=%s", w.Code, w.Body.String())
	}
	authorizer.err = nil
	h, err = NewHistoryHandler(&historyEvidenceFixture{}, &jobReaderFixture{}, authorizer, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history?cursor=not-a-cursor", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestProjectHistoryWithoutHideKeepsAllCommitEvidence(t *testing.T) {
	got := projectHistory([]contracts.CommitHistoryEvent{
		{ID: 2, ExecutionID: "apply", MigrationID: "same", Direction: contracts.DirectionApply},
		{ID: 3, ExecutionID: "rollback", MigrationID: "same", Direction: contracts.DirectionRollback, RevertsExecutionID: "apply"},
	}, nil, false)
	if len(got) != 2 || got[0].ExecutionID != "apply" || got[1].ExecutionID != "rollback" {
		t.Fatalf("projectHistory() = %+v, want both ordered commit events", got)
	}
}

func TestProjectHistorySanitizesAttemptErrorCode(t *testing.T) {
	got := projectHistory(nil, []contracts.JobAttemptSummary{{AttemptID: "bad", ErrorCode: "password=secret"}}, false)
	if len(got) != 1 || got[0].ErrorCode != "EXECUTION_FAILED" {
		t.Fatalf("unsafe error code exposed: %+v", got)
	}
}

func TestPaginateHistoryUsesStableBoundedCursor(t *testing.T) {
	records := make([]historyRecord, historyPageSize+1)
	for i := range records {
		records[i] = historyRecord{RecordKind: historyRecordCommit, RecordID: string(rune(i + 1)), EventTime: time.Unix(int64(i), 0)}
	}
	first, cursor, err := paginateHistory(records, "")
	if err != nil || len(first) != historyPageSize || cursor == "" {
		t.Fatalf("first page: len=%d cursor=%q err=%v", len(first), cursor, err)
	}
	second, next, err := paginateHistory(records, cursor)
	if err != nil || len(second) != 1 || next != "" || second[0].RecordID != records[historyPageSize].RecordID {
		t.Fatalf("second page: %+v cursor=%q err=%v", second, next, err)
	}
	if _, _, err := paginateHistory(records, "not-a-cursor"); err == nil {
		t.Fatal("malformed cursor accepted")
	}
}

func TestHideRollbackPairsBeforePaginatingHistory(t *testing.T) {
	commits := []contracts.CommitHistoryEvent{
		{ID: 1, ExecutionID: "rolled", MigrationID: "1", Direction: contracts.DirectionApply},
		{ID: 2, ExecutionID: "rollback", MigrationID: "1", Direction: contracts.DirectionRollback, RevertsExecutionID: "rolled"},
	}
	for i := 0; i < historyPageSize; i++ {
		commits = append(commits, contracts.CommitHistoryEvent{ID: int64(i + 3), ExecutionID: contracts.ExecutionID("keep-" + string(rune('a'+i))), MigrationID: "other", Direction: contracts.DirectionApply})
	}
	page, cursor, err := paginateHistory(projectHistory(commits, nil, true), "")
	if err != nil || len(page) != historyPageSize || cursor != "" {
		t.Fatalf("page=%d cursor=%q err=%v, want 50 visible records without next cursor", len(page), cursor, err)
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
