package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/platform"
)

type postgresHistoryEvidence struct {
	calls     int
	pageLimit int
	events    []contracts.CommitHistoryEvent
}

type countedAttemptPageReader struct {
	contracts.DatabaseAttemptPageReader
	calls int
}

func (r *countedAttemptPageReader) ListDatabaseAttemptsPage(ctx context.Context, databaseID contracts.DatabaseID, afterTime time.Time, afterRecordID string, limit int) ([]contracts.JobAttemptSummary, error) {
	r.calls++
	return r.DatabaseAttemptPageReader.ListDatabaseAttemptsPage(ctx, databaseID, afterTime, afterRecordID, limit)
}

func (*postgresHistoryEvidence) ActiveHead(context.Context, contracts.DatabaseID) (contracts.ActiveHeadState, error) {
	return contracts.ActiveHeadState{}, nil
}
func (*postgresHistoryEvidence) RollbackOrigins(context.Context, contracts.DatabaseID, int64) (map[string]contracts.ExecutionID, error) {
	return map[string]contracts.ExecutionID{}, nil
}
func (e *postgresHistoryEvidence) ListCommitHistory(context.Context, contracts.DatabaseID) ([]contracts.CommitHistoryEvent, error) {
	e.calls++
	return []contracts.CommitHistoryEvent{}, nil
}
func (e *postgresHistoryEvidence) ListCommitHistoryPage(_ context.Context, _ contracts.DatabaseID, afterTime time.Time, afterRecordID string, limit int, _ bool) ([]contracts.CommitHistoryEvent, error) {
	e.calls++
	e.pageLimit = limit
	page := make([]contracts.CommitHistoryEvent, 0, len(e.events))
	for _, event := range e.events {
		recordID := "commit:" + fmt.Sprint(event.ID)
		if afterTime.IsZero() || event.CommittedAt.After(afterTime) || event.CommittedAt.Equal(afterTime) && recordID > afterRecordID {
			page = append(page, event)
		}
	}
	if len(page) > limit {
		page = page[:limit]
	}
	return page, nil
}
func (*postgresHistoryEvidence) BatchProgress(context.Context, contracts.DatabaseID, contracts.ExecutionID) (contracts.BatchCheckpointState, error) {
	return contracts.BatchCheckpointState{}, nil
}

func TestPostgresJobAndHistoryAPIsEnforceTargetAccess(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("PLATFORM_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("set PLATFORM_TEST_DATABASE_URL to a dedicated platform_test database")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Path != "/platform_test" {
		t.Fatal("use dedicated platform_test database")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	schema := fmt.Sprintf("test_api_jobs_history_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	if _, err := db.ExecContext(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var userID, databaseA, databaseB, groupID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO users(username,password_hash) VALUES('api-reader','hash') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	for i, destination := range []*int64{&databaseA, &databaseB} {
		if err := db.QueryRowContext(ctx, `INSERT INTO database_connections(name,host,port,database_name,username,ssl_mode,password_ciphertext) VALUES($1,'localhost',5432,'target','reader','disable',$2) RETURNING id`, fmt.Sprintf("target-%d", i), make([]byte, 29)).Scan(destination); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO groups(name) VALUES('reader-group') RETURNING id`).Scan(&groupID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO group_memberships(group_id,user_id) VALUES($1,$2)`, groupID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO group_database_access(group_id,database_id,level) VALUES($1,$2,1)`, groupID, databaseA); err != nil {
		t.Fatal(err)
	}
	for i, databaseID := range []int64{databaseA, databaseB} {
		if _, err := db.ExecContext(ctx, `INSERT INTO jobs(id,request_id,execution_id,database_id,direction,mode,status,actor_id,idempotency_key,idempotency_hash,plan_payload) VALUES($1,$2,$3,$4,'APPLY','NORMAL','PENDING',$5,$6,repeat('a',64),'{}')`, fmt.Sprintf("job-%d", i), fmt.Sprintf("request-%d", i), fmt.Sprintf("execution-%d", i), fmt.Sprint(databaseID), fmt.Sprint(userID), fmt.Sprintf("key-%d", i)); err != nil {
			t.Fatal(err)
		}
	}

	sessions := &testSessions{user: contracts.UserID(fmt.Sprint(userID))}
	jobStore := jobs.NewPostgresJobStore(db)
	reader := jobStore.AsContractReader()
	authorizer := platform.NewService(db)
	jobAPI, err := NewJobHandler(reader, authorizer, sessions)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		want int
	}{{"/api/v1/jobs/job-0", http.StatusOK}, {"/api/v1/jobs/job-1", http.StatusNotFound}} {
		w := httptest.NewRecorder()
		jobAPI.ServeHTTP(w, httptest.NewRequest(http.MethodGet, test.path, nil))
		if w.Code != test.want {
			t.Fatalf("GET %s = %d body=%s, want %d", test.path, w.Code, w.Body.String(), test.want)
		}
	}
	evidence := &postgresHistoryEvidence{}
	attemptReader := &countedAttemptPageReader{DatabaseAttemptPageReader: jobStore}
	for i := 1; i <= 51; i++ {
		evidence.events = append(evidence.events, contracts.CommitHistoryEvent{
			ID: int64(i), ExecutionID: contracts.ExecutionID(fmt.Sprintf("history-exec-%d", i)),
			MigrationID: "migration", Direction: contracts.DirectionApply,
			CommittedAt: time.Date(2026, 11, 7, 10, 0, i, 0, time.UTC),
		})
	}
	historyAPI, err := NewHistoryHandler(evidence, attemptReader, authorizer, sessions)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	historyAPI.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/databases/%d/history", databaseB), nil))
	if w.Code != http.StatusForbidden || evidence.calls != 0 || attemptReader.calls != 0 {
		t.Fatalf("unauthorized history status=%d evidence_reads=%d attempt_reads=%d", w.Code, evidence.calls, attemptReader.calls)
	}
	w = httptest.NewRecorder()
	historyAPI.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/databases/%d/history", databaseA), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("authorized history status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Data struct {
			Records    []json.RawMessage `json:"records"`
			NextCursor string            `json:"next_cursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Records) != 50 || response.Data.NextCursor == "" || evidence.pageLimit != 51 || attemptReader.calls != 1 {
		t.Fatalf("records=%d next_cursor=%q source_limit=%d attempt_reads=%d", len(response.Data.Records), response.Data.NextCursor, evidence.pageLimit, attemptReader.calls)
	}

	// Exercise the endpoint actually installed by cmd/web, backed by immutable
	// PostgreSQL audit rows. Equal timestamps stress the unique record cursor.
	if _, err := db.ExecContext(ctx, `UPDATE jobs SET status='SUCCESS',plan_payload='{"MigrationID":"9","RevisionID":"9:1","Version":1,"PlanChecksum":"frozen"}' WHERE id='job-0'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_attempts(id,job_id,execution_id,attempt_no,worker_id,status,started_at,finished_at)
	 SELECT 'failed-'||n,'job-0','execution-0',n,'fixture-worker','FAILED','2026-11-07 10:00Z','2026-11-07 10:01Z' FROM generate_series(1,123) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_attempts(id,job_id,execution_id,attempt_no,worker_id,status,started_at,finished_at)
	 VALUES('success','job-0','execution-0',124,'fixture-worker','COMMITTED','2026-11-07 10:00Z','2026-11-07 10:01Z')`); err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"FAILED", "SUCCESS"} {
		jobID := fmt.Sprintf("rollback-job-%d", i)
		if _, err := db.ExecContext(ctx, `INSERT INTO jobs(id,request_id,execution_id,database_id,direction,mode,status,actor_id,idempotency_key,idempotency_hash,plan_payload)
		 VALUES($1,$1,$1,$2,'ROLLBACK','NORMAL',$3,$4,$1,repeat('a',64),'{"MigrationID":"9","RevisionID":"9:1","Version":1,"OriginExecutionID":"execution-0"}')`, jobID, fmt.Sprint(databaseA), status, fmt.Sprint(userID)); err != nil {
			t.Fatal(err)
		}
		attemptStatus := "FAILED"
		if status == "SUCCESS" {
			attemptStatus = "COMMITTED"
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO job_attempts(id,job_id,execution_id,attempt_no,worker_id,status,started_at,finished_at)
		 VALUES($1,$1,$1,1,'fixture-worker',$2,'2026-11-07 10:00Z','2026-11-07 10:01Z')`, jobID, attemptStatus); err != nil {
			t.Fatal(err)
		}
	}
	evidence.events = nil
	active, err := NewExecutionHandler(jobStore, evidence, authorizer, sessions)
	if err != nil {
		t.Fatal(err)
	}
	beforeReads := evidence.calls
	denied := executionGET(active, fmt.Sprintf("/api/v1/databases/%d/history", databaseB))
	if denied.Code != 403 || evidence.calls != beforeReads || strings.Contains(denied.Body.String(), "frozen") {
		t.Fatal("active history authorization failed")
	}
	for _, hide := range []bool{false, true} {
		cursor := ""
		seen := map[string]bool{}
		for page := 0; page < 20; page++ {
			path := fmt.Sprintf("/api/v1/databases/%d/history?limit=17&hide_rollback=%t", databaseA, hide)
			if cursor != "" {
				path += "&cursor=" + url.QueryEscape(cursor)
			}
			result := executionGET(active, path)
			var body struct {
				Data struct {
					Events []historyJSON `json:"events"`
					Next   *string       `json:"next_cursor"`
				} `json:"data"`
			}
			if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &body) != nil {
				t.Fatalf("active history: %s", result.Body.String())
			}
			for _, event := range body.Data.Events {
				if seen[event.RecordID] {
					t.Fatalf("duplicate %s", event.RecordID)
				}
				seen[event.RecordID] = true
				if event.MigrationID != "9" || event.RevisionID != "9:1" || event.Version != "1" || event.ActorID != sessions.user {
					t.Fatalf("missing metadata %+v", event)
				}
				if hide && event.Status == contracts.JobStatusSuccess {
					t.Fatalf("successful pair visible: %+v", event)
				}
			}
			if body.Data.Next == nil {
				break
			}
			cursor = *body.Data.Next
		}
		want := 126
		if hide {
			want = 124
		}
		if len(seen) != want || !seen["attempt:failed-1"] || !seen["attempt:rollback-job-0"] {
			t.Fatalf("hide=%t records=%d want=%d", hide, len(seen), want)
		}
	}
}
