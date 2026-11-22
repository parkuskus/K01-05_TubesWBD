package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
)

type executionFixture struct {
	level         contracts.AccessLevel
	job           jobs.Job
	head          contracts.ActiveHeadState
	events        []contracts.CommitHistoryEvent
	reads         int
	err           error
	listed        []contracts.JobSummary
	attempts      []contracts.JobAttemptSummary
	failedOrigins map[string]contracts.ExecutionID
	imported      map[contracts.ExecutionID]bool
}

func (f *executionFixture) FailedForwardOrigins(context.Context, contracts.DatabaseID, int64, contracts.ExecutionID) (map[string]contracts.ExecutionID, error) {
	f.reads++
	if f.failedOrigins != nil {
		return f.failedOrigins, f.err
	}
	return map[string]contracts.ExecutionID{}, f.err
}

func (f *executionFixture) ListAttemptHistoryPage(context.Context, contracts.DatabaseID, time.Time, string, int, bool) ([]contracts.AttemptHistory, error) {
	f.reads++
	return []contracts.AttemptHistory{}, f.err
}
func (f *executionFixture) RecordedHistoryJobs(context.Context, contracts.DatabaseID, []contracts.JobID) (map[contracts.JobID]bool, error) {
	return map[contracts.JobID]bool{}, f.err
}

func (f *executionFixture) ImportedLegacyExecutions(context.Context, contracts.DatabaseID, []contracts.ExecutionID) (map[contracts.ExecutionID]bool, error) {
	return f.imported, f.err
}

func (f *executionFixture) RequirePlatformAdmin(context.Context, contracts.UserID) error { return nil }
func (f *executionFixture) RequireDatabaseAccess(_ context.Context, _ contracts.UserID, _ contracts.DatabaseID, action contracts.DatabaseAction) error {
	if !f.level.Allows(action) {
		return contracts.ErrForbidden
	}
	return nil
}
func (f *executionFixture) GetByID(context.Context, contracts.JobID) (jobs.Job, error) {
	return f.job, f.err
}
func (f *executionFixture) ListJobAttempts(context.Context, contracts.JobID) ([]contracts.JobAttemptSummary, error) {
	f.reads++
	if f.attempts != nil {
		return f.attempts, f.err
	}
	return []contracts.JobAttemptSummary{{AttemptID: "a1", AttemptNo: 1, ExecutedSQL: "SELECT 1", Status: contracts.AttemptStatusRolledBack}}, f.err
}
func (f *executionFixture) ListDatabaseJobsPage(ctx context.Context, id contracts.DatabaseID, before time.Time, beforeID contracts.JobID, limit int) ([]contracts.JobSummary, error) {
	return f.ListDatabaseJobsPageFiltered(ctx, id, "", before, beforeID, limit)
}
func (f *executionFixture) ListDatabaseJobsPageFiltered(_ context.Context, _ contracts.DatabaseID, status contracts.JobStatus, before time.Time, beforeID contracts.JobID, limit int) ([]contracts.JobSummary, error) {
	if limit < 1 || limit > 101 {
		panic("unbounded jobs")
	}
	f.reads++
	if f.listed == nil {
		if status == "" || f.job.Status == status {
			return []contracts.JobSummary{f.job.Summary()}, f.err
		}
		return []contracts.JobSummary{}, f.err
	}
	allJobs := append([]contracts.JobSummary(nil), f.listed...)
	sort.Slice(allJobs, func(i, j int) bool {
		if allJobs[i].CreatedAt.Equal(allJobs[j].CreatedAt) {
			return allJobs[i].JobID > allJobs[j].JobID
		}
		return allJobs[i].CreatedAt.After(allJobs[j].CreatedAt)
	})

	page := make([]contracts.JobSummary, 0)
	for _, job := range allJobs {
		if status != "" && job.Status != status {
			continue
		}
		if before.IsZero() || job.CreatedAt.Before(before) || job.CreatedAt.Equal(before) && job.JobID < beforeID {
			page = append(page, job)
		}
	}
	if len(page) > limit {
		page = page[:limit]
	}
	return page, f.err
}
func (f *executionFixture) ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	f.reads++
	return f.head, f.err
}
func (f *executionFixture) ListCommitHistoryPage(_ context.Context, _ contracts.DatabaseID, after time.Time, recordID string, limit int, hide bool) ([]contracts.CommitHistoryEvent, error) {
	f.reads++
	if limit < 1 || limit > 101 {
		panic("unbounded history")
	}
	events := append([]contracts.CommitHistoryEvent(nil), f.events...)
	sort.Slice(events, func(i, j int) bool {
		if events[i].CommittedAt.Equal(events[j].CommittedAt) {
			return "commit:"+strconv.FormatInt(events[i].ID, 10) < "commit:"+strconv.FormatInt(events[j].ID, 10)
		}
		return events[i].CommittedAt.Before(events[j].CommittedAt)
	})
	if hide {
		events = execution.FilterHideRollbacks(events)
	}
	page := make([]contracts.CommitHistoryEvent, 0)
	for _, e := range events {
		if after.IsZero() || e.CommittedAt.After(after) || e.CommittedAt.Equal(after) && "commit:"+strconv.FormatInt(e.ID, 10) > recordID {
			page = append(page, e)
		}
	}
	if len(page) > limit {
		page = page[:limit]
	}
	return page, f.err
}
func (f *executionFixture) RollbackOrigins(_ context.Context, _ contracts.DatabaseID, nextVersion int64) (map[string]contracts.ExecutionID, error) {
	f.reads++
	origins := make(map[string]contracts.ExecutionID)
	for _, e := range f.events {
		if e.Version == nextVersion && e.Direction == contracts.DirectionRollback {
			origins[string(e.MigrationID)] = e.RevertsExecutionID
		}
	}
	return origins, f.err
}
func (f *executionFixture) BatchProgress(context.Context, contracts.DatabaseID, contracts.ExecutionID) (contracts.BatchCheckpointState, error) {
	return contracts.BatchCheckpointState{}, f.err
}

func executionAPI(t *testing.T, f *executionFixture, sessions *testSessions) http.Handler {
	t.Helper()
	h, err := NewExecutionHandler(f, f, f, sessions)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func executionGET(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestExecutionAPIAuthorizesBeforeReadingSQL(t *testing.T) {
	for _, path := range []string{"/api/v1/jobs/j1", "/api/v1/jobs/j1/attempts", "/api/v1/databases/2/jobs", "/api/v1/databases/2/history"} {
		t.Run(path, func(t *testing.T) {
			f := &executionFixture{job: jobs.Job{ID: "j1", DatabaseID: "2"}}
			h := executionAPI(t, f, &testSessions{user: "1"})
			w := executionGET(h, path)
			if w.Code != 403 || f.reads != 0 || strings.Contains(w.Body.String(), "SELECT") {
				t.Fatalf("unauthorized response: %d %s, reads %d", w.Code, w.Body.String(), f.reads)
			}
		})
	}
}

func TestExecutionAPIExposesFailedOriginsOnlyWithoutRecoveryGate(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewOnly, failedOrigins: map[string]contracts.ExecutionID{"11": "failed-up"}}
	h := executionAPI(t, f, &testSessions{user: "1"})
	for _, reason := range []contracts.GateReason{"", contracts.GateReasonPartial, contracts.GateReasonPartiallyReverted, contracts.GateReasonUnknown} {
		f.head.UnresolvedReason = reason
		w := executionGET(h, "/api/v1/databases/2/history?hide_rollback=true")
		var body struct {
			Data struct {
				Origins map[string]contracts.ExecutionID `json:"failed_forward_origins"`
			} `json:"data"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatal(w.Body.String())
		}
		if (body.Data.Origins["11"] == "failed-up") != (reason == "") {
			t.Fatalf("gate %s exposed wrong forward origin: %s", reason, w.Body.String())
		}
	}
}

func TestExecutionAPIUsesMappingRatherThanIDPrefixForImportedSQL(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewOnly, imported: map[contracts.ExecutionID]bool{"mapped-source": true}, events: []contracts.CommitHistoryEvent{
		{ID: 1, ExecutionID: "mapped-source", ExecutedSQL: "SELECT 'legacy source'"},
		{ID: 2, ExecutionID: "legacy-unmapped", ExecutedSQL: "SELECT 'committed source'"},
	}}
	h := executionAPI(t, f, &testSessions{user: "1"})
	w := executionGET(h, "/api/v1/databases/2/history")
	var body struct {
		Data struct {
			Events []historyJSON `json:"events"`
		} `json:"data"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Data.Events) != 2 {
		t.Fatal(w.Body.String())
	}
	legacy, committed := body.Data.Events[0], body.Data.Events[1]
	if legacy.SQLCapture != "LEGACY_UNVERIFIED" || legacy.ExecutedSQL != "" || legacy.LegacySQL != f.events[0].ExecutedSQL || legacy.AttemptID != "" {
		t.Fatalf("imported SQL became an executed snapshot: %+v", legacy)
	}
	if committed.SQLCapture != "COMMIT_PROOF" || committed.ExecutedSQL != f.events[1].ExecutedSQL || committed.LegacySQL != "" {
		t.Fatalf("unmapped commit changed: %+v", committed)
	}
}

func TestExecutionAPIUsesSafeWireDTOsAndMasksRecoveryForViewOnly(t *testing.T) {
	for _, level := range []contracts.AccessLevel{contracts.AccessViewOnly, contracts.AccessViewEdit} {
		f := &executionFixture{level: level, head: contracts.ActiveHeadState{UnresolvedExecutionID: "E1", UnresolvedReason: contracts.GateReasonPartial}, job: jobs.Job{ID: "j1", DatabaseID: "2", ExecutionID: "E1", Status: contracts.JobStatusPartial, LeaseToken: "private-lease", IdempotencyKey: "private-key", Plan: contracts.ExecutionPlan{MigrationID: "3", RevisionID: "3:2", UpSQL: "private-plan"}}}
		h := executionAPI(t, f, &testSessions{user: "1"})
		w := executionGET(h, "/api/v1/jobs/j1")
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		var body struct {
			Data struct {
				Job struct {
					Revision     int                       `json:"revision"`
					Origin       string                    `json:"origin_execution_id"`
					Capabilities contracts.JobCapabilities `json:"capabilities"`
				} `json:"job"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.Job.Revision != 2 || body.Data.Job.Origin != "E1" || body.Data.Job.Capabilities.RequestResume != (level == contracts.AccessViewEdit) {
			t.Fatal(w.Body.String())
		}
		if strings.Contains(w.Body.String(), "private-") {
			t.Fatal("private queue fields leaked")
		}
		w = executionGET(h, "/api/v1/jobs/j1/attempts")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"executed_sql":"SELECT 1"`) || !strings.Contains(w.Body.String(), `"status":"ROLLED_BACK"`) {
			t.Fatal(w.Body.String())
		}
	}
}

func TestExecutionAPIHideRollbackBeforePagination(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewOnly, head: contracts.ActiveHeadState{Version: 1}}
	for i := 1; i <= 55; i++ {
		f.events = append(f.events, contracts.CommitHistoryEvent{ID: int64(i), ExecutionID: contracts.ExecutionID("E" + strconv.Itoa(i)), MigrationID: "2", Direction: contracts.DirectionApply, Version: 2, CommittedAt: time.Date(2026, 11, 11, 0, 0, i, 0, time.UTC)})
	}
	f.events[51].Direction = contracts.DirectionRollback
	f.events[51].RevertsExecutionID = "E2"
	h := executionAPI(t, f, &testSessions{user: "1"})
	w := executionGET(h, "/api/v1/databases/2/history?hide_rollback=true")
	var body struct {
		Data struct {
			Events     []historyJSON     `json:"events"`
			NextCursor string            `json:"next_cursor"`
			Origins    map[string]string `json:"rollback_origins"`
		} `json:"data"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatal(w.Body.String())
	}
	if len(body.Data.Events) != 50 || body.Data.NextCursor == "" || body.Data.Origins["2"] != "E2" {
		t.Fatal(w.Body.String())
	}
	for _, event := range body.Data.Events {
		if event.ExecutionID == "E2" || event.ExecutionID == "E52" {
			t.Fatal("rollback pair was not hidden before pagination")
		}
	}
	w = executionGET(h, "/api/v1/databases/2/history?hide_rollback=true&cursor="+body.Data.NextCursor)
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Data.Events) != 3 || body.Data.Events[0].ExecutionID != "E53" {
		t.Fatal(w.Body.String())
	}
	if len(f.events) != 55 {
		t.Fatal("history was mutated")
	}
}

func TestExecutionAPIRouteErrors(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewEdit}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/v1/jobs/j1?sql=1", 400}, {"/api/v1/jobs/j1/other", 404},
		{"/api/v1/databases/2/history?cursor=-1", 400}, {"/api/v1/databases/2/history?cursor=bad", 400},
		{"/api/v1/databases/2/history?hide_rollback=yes", 400}, {"/api/v1/databases/2/history?hide_rollback=true&hide_rollback=false", 400},
	} {
		if w := executionGET(executionAPI(t, f, &testSessions{user: "1"}), tc.path); w.Code != tc.status {
			t.Fatalf("%s: %d", tc.path, w.Code)
		}
	}
	for _, tc := range []struct {
		err    error
		status int
	}{{jobs.ErrJobNotFound, 404}, {errors.New("private error"), 503}} {
		f.err = tc.err
		w := executionGET(executionAPI(t, f, &testSessions{user: "1"}), "/api/v1/jobs/j1")
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private error") {
			t.Fatal(w.Body.String())
		}
	}
	w := executionGET(executionAPI(t, f, &testSessions{}), "/api/v1/jobs/j1")
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestExecutionAPIRecoveryTracksCurrentGateAndOriginalScope(t *testing.T) {
	for _, tc := range []struct {
		name               string
		gate               contracts.ActiveHeadState
		resume, compensate bool
	}{
		{"resolved", contracts.ActiveHeadState{}, false, false},
		{"other execution", contracts.ActiveHeadState{UnresolvedExecutionID: "other", UnresolvedReason: contracts.GateReasonPartial}, false, false},
		{"unknown", contracts.ActiveHeadState{UnresolvedExecutionID: "E1", UnresolvedReason: contracts.GateReasonUnknown}, false, false},
		{"partial", contracts.ActiveHeadState{UnresolvedExecutionID: "E1", UnresolvedReason: contracts.GateReasonPartial}, true, true},
		{"partially reverted", contracts.ActiveHeadState{UnresolvedExecutionID: "E1", UnresolvedReason: contracts.GateReasonPartiallyReverted}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &executionFixture{level: contracts.AccessViewEdit, head: tc.gate, job: jobs.Job{ID: "j1", DatabaseID: "2", ExecutionID: "recovery-job", Direction: contracts.DirectionResume, Status: contracts.JobStatusPartial, Plan: contracts.ExecutionPlan{OriginExecutionID: "E1"}}}
			w := executionGET(executionAPI(t, f, &testSessions{user: "1"}), "/api/v1/jobs/j1")
			var body struct {
				Data struct {
					Job struct {
						Capabilities contracts.JobCapabilities `json:"capabilities"`
						Origin       string                    `json:"origin_execution_id"`
					} `json:"job"`
				} `json:"data"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
				t.Fatal(w.Body.String())
			}
			if body.Data.Job.Origin != "E1" || body.Data.Job.Capabilities.RequestResume != tc.resume || body.Data.Job.Capabilities.RequestCompensation != tc.compensate {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestExecutionAPIBatchRollbackKeepsCompensationOrigin(t *testing.T) {
	f := &executionFixture{
		level: contracts.AccessViewEdit,
		head:  contracts.ActiveHeadState{UnresolvedExecutionID: "original-batch", UnresolvedReason: contracts.GateReasonPartiallyReverted},
		job:   jobs.Job{ID: "rollback-job", DatabaseID: "2", ExecutionID: "rollback-execution", Direction: contracts.DirectionRollback, Mode: contracts.ModeBatch, Status: contracts.JobStatusPartiallyReverted, Plan: contracts.ExecutionPlan{OriginExecutionID: "original-batch"}},
	}
	w := executionGET(executionAPI(t, f, &testSessions{user: "1"}), "/api/v1/jobs/rollback-job")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"origin_execution_id":"original-batch"`) || !strings.Contains(w.Body.String(), `"request_compensation":true`) {
		t.Fatal(w.Body.String())
	}
}

func TestExecutionAPIJobsPageKeepsTiesAndSanitizesErrors(t *testing.T) {
	now := time.Date(2026, 11, 11, 1, 0, 0, 0, time.UTC)
	f := &executionFixture{level: contracts.AccessViewOnly}
	for i := 60; i > 0; i-- {
		f.listed = append(f.listed, contracts.JobSummary{JobID: contracts.JobID(fmt.Sprintf("job-%02d", i)), CreatedAt: now, ErrorCode: "password=secret", ErrorMessage: "password=secret", Capabilities: contracts.JobCapabilities{RequestResume: true}})
	}
	h := executionAPI(t, f, &testSessions{user: "1"})
	seen := map[contracts.JobID]bool{}
	path := "/api/v1/databases/2/jobs?limit=50"
	for page := 0; page < 2; page++ {
		w := executionGET(h, path)
		var body struct {
			Data struct {
				Jobs       []contracts.JobSummary `json:"jobs"`
				NextCursor *string                `json:"next_cursor"`
			} `json:"data"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || strings.Contains(w.Body.String(), "secret") {
			t.Fatal(w.Body.String())
		}
		want := 50
		if page == 1 {
			want = 10
		}
		if len(body.Data.Jobs) != want {
			t.Fatal(w.Body.String())
		}
		for _, job := range body.Data.Jobs {
			if seen[job.JobID] || job.Capabilities.RequestResume {
				t.Fatal("duplicate job or leaked recovery action")
			}
			seen[job.JobID] = true
		}
		if page == 0 {
			if body.Data.NextCursor == nil {
				t.Fatal("missing cursor")
			}
			path = "/api/v1/databases/2/jobs?limit=50&cursor=" + *body.Data.NextCursor
		} else if body.Data.NextCursor != nil {
			t.Fatal("unexpected next cursor")
		}
	}
	if len(seen) != 60 {
		t.Fatal(len(seen))
	}
}

func TestExecutionAPIRejectsMalformedPagingQueries(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewOnly}
	h := executionAPI(t, f, &testSessions{user: "1"})
	for _, suffix := range []string{"jobs?cursor=", "jobs?cursor=bad", "jobs?cursor=x&cursor=y", "jobs?extra=x", "history?cursor=", "history?cursor=%zz", "history?hide_rollback=%zz", "history?cursor=x&cursor=y"} {
		before := f.reads
		if w := executionGET(h, "/api/v1/databases/2/"+suffix); w.Code != 400 || f.reads != before {
			t.Fatalf("%s: status=%d reads=%d", suffix, w.Code, f.reads-before)
		}
	}
}

func TestExecutionAPISanitizesOperationalErrorsButPreservesAuthorizedSQL(t *testing.T) {
	f := &executionFixture{level: contracts.AccessViewOnly, job: jobs.Job{ID: "j1", DatabaseID: "2", LastErrorCode: "password=secret", LastErrorMessage: "password=secret"}, attempts: []contracts.JobAttemptSummary{{AttemptID: "a1", ExecutedSQL: "SELECT 42", ErrorCode: "password=secret", ErrorMessage: "password=secret", Status: contracts.AttemptStatusFailed}}}
	h := executionAPI(t, f, &testSessions{user: "1"})
	for _, path := range []string{"/api/v1/jobs/j1", "/api/v1/jobs/j1/attempts"} {
		w := executionGET(h, path)
		if w.Code != 200 || strings.Contains(w.Body.String(), "secret") {
			t.Fatal(w.Body.String())
		}
		if strings.HasSuffix(path, "/attempts") && !strings.Contains(w.Body.String(), "SELECT 42") {
			t.Fatal("authorized SQL snapshot lost")
		}
	}
}

func TestExecutionAPIPaginationAndFiltering(t *testing.T) {
	now := time.Date(2026, 11, 11, 2, 0, 0, 0, time.UTC)
	f := &executionFixture{level: contracts.AccessViewEdit, head: contracts.ActiveHeadState{Version: 3}}

	// Seed 30 jobs: 10 PENDING, 10 RUNNING, 10 SUCCESS
	for i := 1; i <= 30; i++ {
		st := contracts.JobStatusPending
		if i > 20 {
			st = contracts.JobStatusSuccess
		} else if i > 10 {
			st = contracts.JobStatusRunning
		}
		f.listed = append(f.listed, contracts.JobSummary{
			JobID:      contracts.JobID(fmt.Sprintf("job-%02d", i)),
			CreatedAt:  now.Add(time.Duration(i) * time.Second),
			Status:     st,
			DatabaseID: "2",
		})
	}

	// Seed history events including rollback
	for i := 1; i <= 25; i++ {
		f.events = append(f.events, contracts.CommitHistoryEvent{
			ID:          int64(i),
			ExecutionID: contracts.ExecutionID(fmt.Sprintf("exec-%02d", i)),
			MigrationID: contracts.MigrationID(fmt.Sprintf("mig-%d", i)),
			Version:     int64(i),
			Direction:   contracts.DirectionApply,
			CommittedAt: now.Add(time.Duration(i) * time.Minute),
		})
	}
	f.events = append(f.events, contracts.CommitHistoryEvent{
		ID:                 26,
		ExecutionID:        "exec-rollback-4",
		MigrationID:        "mig-4",
		Version:            4,
		Direction:          contracts.DirectionRollback,
		RevertsExecutionID: "exec-04",
		CommittedAt:        now.Add(26 * time.Minute),
	})

	h := executionAPI(t, f, &testSessions{user: "1"})

	// 1. Default limit on /jobs must be 25
	w := executionGET(h, "/api/v1/databases/2/jobs")
	if w.Code != 200 {
		t.Fatalf("GET /jobs status=%d body=%s", w.Code, w.Body.String())
	}
	var defaultJobsBody struct {
		Data struct {
			Jobs       []contracts.JobSummary `json:"jobs"`
			NextCursor *string                `json:"next_cursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &defaultJobsBody); err != nil {
		t.Fatal(err)
	}
	if len(defaultJobsBody.Data.Jobs) != 25 {
		t.Fatalf("expected default 25 jobs, got %d", len(defaultJobsBody.Data.Jobs))
	}
	if defaultJobsBody.Data.NextCursor == nil {
		t.Fatal("expected next_cursor for remaining 5 jobs")
	}

	// Page 2 with cursor
	w = executionGET(h, "/api/v1/databases/2/jobs?cursor="+*defaultJobsBody.Data.NextCursor)
	if w.Code != 200 {
		t.Fatalf("GET /jobs page 2 status=%d", w.Code)
	}
	var p2Body struct {
		Data struct {
			Jobs       []contracts.JobSummary `json:"jobs"`
			NextCursor *string                `json:"next_cursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p2Body); err != nil {
		t.Fatal(err)
	}
	if len(p2Body.Data.Jobs) != 5 || p2Body.Data.NextCursor != nil {
		t.Fatalf("expected 5 jobs on page 2, got %d (nextCursor=%v)", len(p2Body.Data.Jobs), p2Body.Data.NextCursor)
	}

	// 2. Custom limit = 10
	w = executionGET(h, "/api/v1/databases/2/jobs?limit=10")
	var customLimitBody struct {
		Data struct {
			Jobs []contracts.JobSummary `json:"jobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &customLimitBody); err != nil || len(customLimitBody.Data.Jobs) != 10 {
		t.Fatalf("expected custom limit 10 jobs, got %d", len(customLimitBody.Data.Jobs))
	}

	// 3. Status filtering
	for _, status := range []contracts.JobStatus{contracts.JobStatusPending, contracts.JobStatusRunning, contracts.JobStatusSuccess} {
		w = executionGET(h, fmt.Sprintf("/api/v1/databases/2/jobs?status=%s", status))
		var filteredBody struct {
			Data struct {
				Jobs []contracts.JobSummary `json:"jobs"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &filteredBody); err != nil {
			t.Fatal(err)
		}
		if len(filteredBody.Data.Jobs) != 10 {
			t.Fatalf("status %s: expected 10 jobs, got %d", status, len(filteredBody.Data.Jobs))
		}
		for _, j := range filteredBody.Data.Jobs {
			if j.Status != status {
				t.Fatalf("expected job status %s, got %s", status, j.Status)
			}
		}
	}

	// 4. Invalid limits and status
	for _, query := range []string{"limit=0", "limit=101", "limit=abc", "status=FOOBAR", "unknown_param=1"} {
		w = executionGET(h, "/api/v1/databases/2/jobs?"+query)
		if w.Code != 400 {
			t.Fatalf("query %s: expected 400, got %d", query, w.Code)
		}
	}

	// 5. History bounded pagination with custom limit and rollback origins
	w = executionGET(h, "/api/v1/databases/2/history?limit=15")
	if w.Code != 200 {
		t.Fatalf("GET /history limit=15 status=%d", w.Code)
	}
	var historyBody struct {
		Data struct {
			Events          []historyJSON                    `json:"events"`
			NextCursor      *string                          `json:"next_cursor"`
			ActiveHead      any                              `json:"active_head"`
			RollbackOrigins map[string]contracts.ExecutionID `json:"rollback_origins"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &historyBody); err != nil {
		t.Fatal(err)
	}
	if len(historyBody.Data.Events) != 15 {
		t.Fatalf("expected 15 history events, got %d", len(historyBody.Data.Events))
	}
	if historyBody.Data.NextCursor == nil {
		t.Fatal("expected next_cursor for remaining history events")
	}
	if historyBody.Data.RollbackOrigins["mig-4"] != "exec-04" {
		t.Fatalf("expected rollback origin for mig-4 = exec-04, got %s", historyBody.Data.RollbackOrigins["mig-4"])
	}

	// 6. Capabilities on GET /jobs/{id}
	f.job = jobs.Job{
		ID:          "job-test-cap",
		DatabaseID:  "2",
		ExecutionID: "exec-part",
		Status:      contracts.JobStatusPartial,
		Plan: contracts.ExecutionPlan{
			MigrationID:        "mig-4",
			RevisionID:         "mig-4:1",
			OriginExecutionID:  "exec-part",
			ExpectedActiveHead: "exec-03",
		},
	}
	f.head = contracts.ActiveHeadState{
		ExecutionID:           "exec-03",
		UnresolvedExecutionID: "exec-part",
		UnresolvedReason:      contracts.GateReasonPartial,
	}

	w = executionGET(h, "/api/v1/jobs/job-test-cap")
	if w.Code != 200 {
		t.Fatalf("GET /jobs/job-test-cap status=%d", w.Code)
	}
	var singleJobBody struct {
		Data struct {
			Job struct {
				JobID             contracts.JobID           `json:"job_id"`
				MigrationID       contracts.MigrationID     `json:"migration_id"`
				Revision          int                       `json:"revision"`
				ExpectedHead      contracts.ExecutionID     `json:"expected_head"`
				OriginExecutionID contracts.ExecutionID     `json:"origin_execution_id"`
				Capabilities      contracts.JobCapabilities `json:"capabilities"`
			} `json:"job"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &singleJobBody); err != nil {
		t.Fatal(err)
	}
	if singleJobBody.Data.Job.JobID != "job-test-cap" ||
		singleJobBody.Data.Job.MigrationID != "mig-4" ||
		singleJobBody.Data.Job.Revision != 1 ||
		singleJobBody.Data.Job.ExpectedHead != "exec-03" ||
		singleJobBody.Data.Job.OriginExecutionID != "exec-part" ||
		!singleJobBody.Data.Job.Capabilities.RequestResume ||
		!singleJobBody.Data.Job.Capabilities.RequestCompensation {
		t.Fatalf("unexpected single job details: %+v", singleJobBody.Data.Job)
	}
}
