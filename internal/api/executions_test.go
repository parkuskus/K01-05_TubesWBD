package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type executionFixture struct {
	level  contracts.AccessLevel
	job    jobs.Job
	head   contracts.ActiveHeadState
	events []contracts.CommitHistoryEvent
	reads  int
	err    error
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
	return []contracts.JobAttemptSummary{{AttemptID: "a1", AttemptNo: 1, ExecutedSQL: "SELECT 1", Status: contracts.AttemptStatusRolledBack}}, f.err
}
func (f *executionFixture) ListDatabaseJobs(context.Context, contracts.DatabaseID) ([]contracts.JobSummary, error) {
	f.reads++
	return []contracts.JobSummary{f.job.Summary()}, f.err
}
func (f *executionFixture) ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	f.reads++
	return f.head, f.err
}
func (f *executionFixture) ListCommitHistory(context.Context, contracts.DatabaseID) ([]contracts.CommitHistoryEvent, error) {
	f.reads++
	return f.events, f.err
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
	f := &executionFixture{level: contracts.AccessViewOnly}
	for i := 1; i <= 55; i++ {
		f.events = append(f.events, contracts.CommitHistoryEvent{ID: int64(i), ExecutionID: contracts.ExecutionID("E" + strconv.Itoa(i)), MigrationID: "2", Direction: contracts.DirectionApply, Version: 2})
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
	if len(body.Data.Events) != 50 || body.Data.NextCursor != "51" || body.Data.Origins["2"] != "E2" {
		t.Fatal(w.Body.String())
	}
	for _, event := range body.Data.Events {
		if event.ExecutionID == "E2" || event.ExecutionID == "E52" {
			t.Fatal("rollback pair was not hidden before pagination")
		}
	}
	w = executionGET(h, "/api/v1/databases/2/history?hide_rollback=true&cursor=51")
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
