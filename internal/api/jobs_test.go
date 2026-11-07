package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type jobReaderFixture struct {
	job       contracts.JobSummary
	attempts  []contracts.JobAttemptSummary
	err       error
	calls     []string
	pageLimit int
}

func (f *jobReaderFixture) GetJob(context.Context, contracts.JobID) (contracts.JobSummary, error) {
	f.calls = append(f.calls, "job")
	return f.job, f.err
}
func (f *jobReaderFixture) ListJobAttempts(context.Context, contracts.JobID) ([]contracts.JobAttemptSummary, error) {
	f.calls = append(f.calls, "job-attempts")
	return f.attempts, f.err
}
func (f *jobReaderFixture) ListDatabaseAttempts(context.Context, contracts.DatabaseID) ([]contracts.JobAttemptSummary, error) {
	f.calls = append(f.calls, "database-attempts")
	return f.attempts, f.err
}
func (f *jobReaderFixture) ListDatabaseAttemptsPage(_ context.Context, _ contracts.DatabaseID, afterTime time.Time, afterRecordID string, limit int) ([]contracts.JobAttemptSummary, error) {
	f.calls = append(f.calls, "database-attempts-page")
	f.pageLimit = limit
	page := make([]contracts.JobAttemptSummary, 0, len(f.attempts))
	for _, attempt := range f.attempts {
		recordID := "attempt:" + string(attempt.AttemptID)
		if afterTime.IsZero() || attempt.StartedAt.After(afterTime) || attempt.StartedAt.Equal(afterTime) && recordID > afterRecordID {
			page = append(page, attempt)
		}
	}
	if len(page) > limit {
		page = page[:limit]
	}
	return page, f.err
}

type apiAccessFixture struct {
	err    error
	action contracts.DatabaseAction
}

func (a *apiAccessFixture) RequirePlatformAdmin(context.Context, contracts.UserID) error { return nil }
func (a *apiAccessFixture) RequireDatabaseAccess(_ context.Context, _ contracts.UserID, _ contracts.DatabaseID, action contracts.DatabaseAction) error {
	a.action = action
	return a.err
}

func TestJobAPIReadsAuthorizedJobAndAttemptsWithoutLeakingSQLOrRawError(t *testing.T) {
	reader := &jobReaderFixture{
		job:      contracts.JobSummary{JobID: "job-1", DatabaseID: "12", Status: contracts.JobStatusFailed, ErrorMessage: "password=secret"},
		attempts: []contracts.JobAttemptSummary{{AttemptID: "att-1", JobID: "job-1", Status: contracts.AttemptStatusFailed, ExecutedSQL: "DROP SECRET", ErrorCode: "XX000", ErrorMessage: "password=secret", StartedAt: time.Now().UTC()}},
	}
	authorizer := &apiAccessFixture{}
	h, err := NewJobHandler(reader, authorizer, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/jobs/job-1", "/api/v1/jobs/job-1/attempts"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "password=secret") || strings.Contains(w.Body.String(), "DROP SECRET") {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if authorizer.action != contracts.ActionViewMigrationHistory {
				t.Fatalf("authorization action = %v", authorizer.action)
			}
		})
	}
}

func TestJobAPIHidesUnauthorizedAndMissingJobIDs(t *testing.T) {
	reader := &jobReaderFixture{job: contracts.JobSummary{JobID: "job-1", DatabaseID: "12"}}
	authorizer := &apiAccessFixture{err: contracts.ErrForbidden}
	h, err := NewJobHandler(reader, authorizer, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/job-1", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unauthorized job status = %d, want 404", w.Code)
	}
	reader.err = errors.New("private database error")
	authorizer.err = nil
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/job-1", nil))
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "private database error") {
		t.Fatalf("backend error status=%d body=%s", w.Code, w.Body.String())
	}
	reader.err = jobs.ErrJobNotFound
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/job-1", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing job status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestJobAPIRequiresSessionAndValidIDs(t *testing.T) {
	h, err := NewJobHandler(&jobReaderFixture{}, &apiAccessFixture{}, &testSessions{})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/not-valid/attempts", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", w.Code)
	}
	h, err = NewJobHandler(&jobReaderFixture{}, &apiAccessFixture{}, &testSessions{user: "7"})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/not@valid", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed job ID status = %d, want 400", w.Code)
	}
}
