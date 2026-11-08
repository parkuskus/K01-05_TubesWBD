package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	calls  int
	hide   bool
	limit  int
}

func (f *historyEvidenceFixture) ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	return contracts.ActiveHeadState{}, f.err
}
func (f *historyEvidenceFixture) ListCommitHistory(context.Context, contracts.DatabaseID) ([]contracts.CommitHistoryEvent, error) {
	return f.events, f.err
}
func (f *historyEvidenceFixture) ListCommitHistoryPage(_ context.Context, _ contracts.DatabaseID, afterTime time.Time, afterRecordID string, limit int, hide bool) ([]contracts.CommitHistoryEvent, error) {
	f.calls++
	f.hide = hide
	f.limit = limit
	if hide {
		return nil, f.err
	}
	page := make([]contracts.CommitHistoryEvent, 0, len(f.events))
	for _, event := range f.events {
		recordID := "commit:" + fmt.Sprint(event.ID)
		if afterTime.IsZero() || event.CommittedAt.After(afterTime) || event.CommittedAt.Equal(afterTime) && recordID > afterRecordID {
			page = append(page, event)
		}
	}
	if len(page) > limit {
		page = page[:limit]
	}
	return page, f.err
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
	if authorizer.action != contracts.ActionViewMigrationHistory || reader.calls[len(reader.calls)-1] != "database-attempts-page" || !evidence.hide {
		t.Fatalf("unexpected access/data calls: action=%v calls=%v", authorizer.action, reader.calls)
	}
}

func TestMergeHistoryPageUsesStableTimestampAndRecordIDCursor(t *testing.T) {
	when := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	records := make([]historyRecord, historyPageSize+1)
	for i := range records {
		records[i] = historyRecord{RecordID: fmt.Sprintf("attempt:%03d", i), EventTime: when}
	}
	page, nextCursor, err := mergeHistoryPage(append(records[:26], records[26:]...))
	if err != nil || len(page) != historyPageSize || nextCursor == "" {
		t.Fatalf("first page len=%d cursor=%q err=%v", len(page), nextCursor, err)
	}
	cursor, err := decodeHistoryCursor(nextCursor)
	if err != nil || cursor.EventTime != when || cursor.RecordID != page[len(page)-1].RecordID {
		t.Fatalf("decoded cursor=%+v err=%v, want last record of page at %v", cursor, err, when)
	}
	remaining := make([]historyRecord, 0)
	for _, record := range records {
		if record.EventTime.After(cursor.EventTime) || record.EventTime.Equal(cursor.EventTime) && record.RecordID > cursor.RecordID {
			remaining = append(remaining, record)
		}
	}
	second, finalCursor, err := mergeHistoryPage(remaining)
	if err != nil || len(second) != 1 || second[0].RecordID != records[historyPageSize].RecordID || finalCursor != "" {
		t.Fatalf("second page=%+v cursor=%q err=%v", second, finalCursor, err)
	}
}

func TestHistoryAPIReadsBoundedPagesAndContinuesAcrossSources(t *testing.T) {
	when := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	evidence := &historyEvidenceFixture{}
	reader := &jobReaderFixture{}
	for i := 1; i <= 30; i++ {
		evidence.events = append(evidence.events, contracts.CommitHistoryEvent{ID: int64(i), ExecutionID: contracts.ExecutionID(fmt.Sprintf("commit-exec-%02d", i)), MigrationID: "m", Direction: contracts.DirectionApply, CommittedAt: when.Add(time.Duration(i) * time.Second)})
		reader.attempts = append(reader.attempts, contracts.JobAttemptSummary{AttemptID: contracts.AttemptID(fmt.Sprintf("%02d", i)), ExecutionID: contracts.ExecutionID(fmt.Sprintf("attempt-exec-%02d", i)), StartedAt: when.Add(time.Duration(i)*time.Second + time.Millisecond)})
	}
	h, err := NewHistoryHandler(evidence, reader, &apiAccessFixture{}, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	readPage := func(cursor string) ([]historyRecord, string) {
		t.Helper()
		path := "/api/v1/databases/12/history"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("history status=%d body=%s", w.Code, w.Body.String())
		}
		var response struct {
			Data struct {
				Records    []historyRecord `json:"records"`
				NextCursor string          `json:"next_cursor"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data.Records, response.Data.NextCursor
	}
	first, cursor := readPage("")
	if len(first) != historyPageSize || cursor == "" || evidence.limit != historyPageSize+1 || reader.pageLimit != historyPageSize+1 {
		t.Fatalf("first page=%d cursor=%q source limits=(%d,%d)", len(first), cursor, evidence.limit, reader.pageLimit)
	}
	second, finalCursor := readPage(cursor)
	if len(second) != 10 || finalCursor != "" {
		t.Fatalf("second page=%d cursor=%q, want 10 and no cursor", len(second), finalCursor)
	}
	seen := make(map[string]bool, len(first)+len(second))
	for _, record := range append(first, second...) {
		if seen[record.RecordID] {
			t.Fatalf("duplicate record across pages: %s", record.RecordID)
		}
		seen[record.RecordID] = true
	}
	if len(seen) != 60 {
		t.Fatalf("records across pages=%d, want 60", len(seen))
	}
	futureCursor, err := json.Marshal(historyCursor{EventTime: when.Add(24 * time.Hour), RecordID: "commit:999"})
	if err != nil {
		t.Fatal(err)
	}
	empty, emptyCursor := readPage(base64.RawURLEncoding.EncodeToString(futureCursor))
	if len(empty) != 0 || emptyCursor != "" {
		t.Fatalf("page beyond history=%+v cursor=%q, want empty", empty, emptyCursor)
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
	evidence := &historyEvidenceFixture{}
	h, err = NewHistoryHandler(evidence, &jobReaderFixture{}, &apiAccessFixture{}, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", func() string {
		data, _ := json.Marshal(historyCursor{EventTime: time.Now().UTC(), RecordID: "commit:\x00"})
		return base64.RawURLEncoding.EncodeToString(data)
	}()} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/databases/12/history?cursor="+url.QueryEscape(token), nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("unsafe cursor %q status=%d body=%s", token, w.Code, w.Body.String())
		}
	}
	if evidence.calls != 0 {
		t.Fatalf("invalid cursor triggered %d evidence reads", evidence.calls)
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

func TestProjectHistoryKeepsAttemptOrderingStableAfterCompletion(t *testing.T) {
	started := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	finished := started.Add(time.Hour)
	got := projectHistory(nil, []contracts.JobAttemptSummary{{
		AttemptID: "attempt-1", StartedAt: started, FinishedAt: &finished,
	}}, false)
	if len(got) != 1 || !got[0].EventTime.Equal(started) {
		t.Fatalf("attempt event time = %v, want stable start time %v", got[0].EventTime, started)
	}
}

func TestMergeHistoryPageBoundsRecordsAndRejectsMalformedCursor(t *testing.T) {
	records := make([]historyRecord, historyPageSize+1)
	for i := range records {
		records[i] = historyRecord{RecordKind: historyRecordCommit, RecordID: fmt.Sprintf("attempt:%03d", i), EventTime: time.Unix(int64(i), 0)}
	}
	first, cursor, err := mergeHistoryPage(records)
	if err != nil || len(first) != historyPageSize || cursor == "" {
		t.Fatalf("first page: len=%d cursor=%q err=%v", len(first), cursor, err)
	}
	decoded, err := decodeHistoryCursor(cursor)
	if err != nil || decoded.RecordID != records[historyPageSize-1].RecordID {
		t.Fatalf("decoded cursor=%+v err=%v", decoded, err)
	}
	if _, err := decodeHistoryCursor("not-a-cursor"); err == nil {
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
	page, cursor, err := mergeHistoryPage(projectHistory(commits, nil, true))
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
