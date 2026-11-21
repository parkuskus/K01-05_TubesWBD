package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/api"
	"if3110.local/db-platform/internal/approval"
	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/definition"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/platform"
)

var errWorkflowCompletionLost = errors.New("test: target committed but queue acknowledgement lost")

type workflowCompletionStore struct {
	*jobs.PostgresJobStore
	loseNext atomic.Bool
}

func (s *workflowCompletionStore) CompleteAttempt(ctx context.Context, in jobs.CompleteAttemptInput) (jobs.Job, jobs.JobAttempt, error) {
	if s.loseNext.Swap(false) {
		return jobs.Job{}, jobs.JobAttempt{}, errWorkflowCompletionLost
	}
	return s.PostgresJobStore.CompleteAttempt(ctx, in)
}

func TestPostgresMigrationWorkflowAPI(t *testing.T) {
	ctx := context.Background()
	db, _, _ := isolatedPostgresDB(t, "PLATFORM_TEST_DATABASE_URL")
	target, targetConfig, schema := isolatedPostgresDB(t, "TARGET_TEST_DATABASE_URL")
	var initialized bool
	if err := target.QueryRowContext(ctx, `SELECT to_regnamespace('if3110_platform') IS NOT NULL`).Scan(&initialized); err != nil {
		t.Fatal(err)
	}
	if initialized {
		targetDSN := os.Getenv("TARGET_TEST_DATABASE_URL")
		if strings.Contains(targetDSN, "target_test") || strings.Contains(targetDSN, "platform_test") {
			if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
				t.Fatalf("could not clean existing if3110_platform in test target: %v", err)
			}
		} else {
			t.Skip("use a fresh disposable target without if3110_platform metadata")
		}
	}
	t.Cleanup(func() { _, _ = target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`) })
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	login := auth.NewAuthenticator(db)
	if err := login.EnsureInitialAdmin(ctx, "Editor", "stage7-password"); err != nil {
		t.Fatal(err)
	}
	admin, err := login.Authenticate(ctx, "Editor", "stage7-password")
	if err != nil {
		t.Fatal(err)
	}
	p := platform.NewService(db)
	viewerID, err := p.CreateUser(ctx, admin, "Viewer", "stage7-password")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(db, auth.SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(db, p, bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	password := targetConfig.Password
	if password == "" {
		password = "disposable-trust-password"
	}
	connection, err := manager.Create(ctx, admin, database.ConnectionInput{Name: "Workflow target", Host: targetConfig.Host, Port: int(targetConfig.Port), Database: targetConfig.Database, Username: targetConfig.User, Password: &password, SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	groups := make(map[contracts.UserID]contracts.GroupID)
	for _, item := range []struct {
		actor contracts.UserID
		name  string
		level contracts.AccessLevel
	}{{admin, "Editors", contracts.AccessViewEdit}, {viewerID, "Viewers", contracts.AccessViewOnly}} {
		group, err := p.CreateGroup(ctx, admin, item.name)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SetMembership(ctx, admin, item.actor, group, true); err != nil {
			t.Fatal(err)
		}
		if err := p.SetGroupLeader(ctx, admin, group, item.actor); err != nil {
			t.Fatal(err)
		}
		if err := p.SetGrant(ctx, admin, group, connection.ID, item.level); err != nil {
			t.Fatal(err)
		}
		groups[item.actor] = group
	}
	definitions, err := definition.NewService(db, p)
	if err != nil {
		t.Fatal(err)
	}
	approvals, err := approval.NewService(db, p, definitions)
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewPostgresJobStore(db)
	evidence, err := execution.NewTargetCommitEvidenceReader(manager)
	if err != nil {
		t.Fatal(err)
	}
	mustHandler := func(handler http.Handler, err error) http.Handler {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	authAPI := mustHandler(api.NewAuthHandler(api.AuthConfig{Authenticator: login, Sessions: sessions}))
	definitionAPI := mustHandler(api.NewDefinitionHandler(definitions, sessions))
	approvalAPI := mustHandler(api.NewApprovalHandler(approvals, sessions, evidence, store.AsContractPublisher()))
	executionAPI := mustHandler(api.NewExecutionHandler(store, evidence, p, sessions))
	routes := http.NewServeMux()
	routes.Handle("/api/v1/databases/{id}/migrations", definitionAPI)
	routes.Handle("/api/v1/databases/{id}/migrations/", definitionAPI)
	routes.Handle("/api/v1/databases/{id}/operation-requests", approvalAPI)
	routes.Handle("/api/v1/operation-requests/", approvalAPI)
	routes.Handle("/api/v1/databases/{id}/jobs", executionAPI)
	routes.Handle("/api/v1/databases/{id}/history", executionAPI)
	routes.Handle("/api/v1/jobs/", executionAPI)
	routes.Handle("/api/", authAPI)
	handler, err := New(Config{Authenticator: login, Sessions: sessions, API: routes, APIOnly: true, CSRFKey: bytes.Repeat([]byte{1}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	clients := map[contracts.UserID]*testClient{admin: newTestClient(t, handler), viewerID: newTestClient(t, handler)}
	tokens := make(map[contracts.UserID]string)
	for actor, client := range clients {
		var body struct {
			Data struct {
				Token string `json:"csrf_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(client.get("/api/v1/csrf").Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		tokens[actor] = body.Data.Token
	}
	request := func(actor contracts.UserID, method, path string, body any, key string, want int) *httptest.ResponseRecorder {
		t.Helper()
		payload, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://example.com"+path, bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", tokens[actor])
		r.Header.Set("Idempotency-Key", key)
		for _, cookie := range clients[actor].cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		clients[actor].saveCookies(w.Result())
		if w.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	for actor, username := range map[contracts.UserID]string{admin: "Editor", viewerID: "Viewer"} {
		request(actor, "POST", "/api/v1/auth/login", map[string]string{"username": username, "password": "stage7-password"}, "", 200)
	}
	gates := execution.NewPostgresGateStore(db)
	queue := &workflowCompletionStore{PostgresJobStore: store}
	pauseBatch := false
	batchExecutor := execution.NewBatchExecutor(gates, store).WithPauseChecker(func(_ context.Context, _ contracts.JobID, next int) bool { return pauseBatch && next > 1 })
	workerConfig := execution.WorkerConfig{WorkerID: "stage7", Queue: queue, ConnProvider: manager, HeadReader: execution.TargetHeadReader{}, Revalidator: approvals, Executor: execution.NewRecoveryExecutor(execution.NewModeDispatchExecutor(execution.NewOrdinaryExecutor(), batchExecutor), gates)}
	worker, err := execution.NewWorker(workerConfig)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + string(connection.ID)
	create := func(title, up, down string) definition.Definition {
		t.Helper()
		w := request(admin, "POST", base+"/migrations", definition.Input{Title: title, UpSQL: up, DownSQL: down, Mode: "NORMAL", BatchPlan: json.RawMessage(`{}`)}, "", 201)
		var body struct {
			Data struct {
				Migration definition.Definition `json:"migration"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		request(admin, "POST", base+"/migrations/"+body.Data.Migration.ID+"/validate", struct{}{}, "", 200)
		return body.Data.Migration
	}
	run := func(m definition.Definition, direction contracts.OperationDirection, head, origin contracts.ExecutionID, want contracts.JobStatus) contracts.JobSummary {
		t.Helper()
		w := request(admin, "POST", base+"/operation-requests", map[string]any{"migration_id": m.ID, "revision": m.Revision, "direction": direction, "expected_head": head, "origin_execution_id": origin}, "", 201)
		var body struct {
			Data struct {
				Request approval.Request `json:"request"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		operation := body.Data.Request
		path := "/api/v1/operation-requests/" + string(operation.ID)
		request(admin, "POST", path+"/enqueue", struct{}{}, "before-approval", 409)
		for _, actor := range []contracts.UserID{admin, viewerID} {
			request(actor, "POST", path+"/approvals", map[string]any{"migration_revision": operation.Revision, "review_round": operation.Round, "group_id": groups[actor], "checksum": operation.Checksum}, "", 200)
		}
		request(viewerID, "POST", path+"/enqueue", struct{}{}, "viewer-forbidden", 403)
		w = request(admin, "POST", path+"/enqueue", struct{}{}, "stage7-"+string(operation.ID), 202)
		var queued struct {
			Data struct {
				Job contracts.JobSummary `json:"job"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil {
			t.Fatal(err)
		}
		duplicate := request(admin, "POST", path+"/enqueue", struct{}{}, "stage7-"+string(operation.ID), 202)
		if !strings.Contains(duplicate.Body.String(), string(queued.Data.Job.JobID)) {
			t.Fatal("enqueue was not idempotent")
		}
		lostCompletion := queue.loseNext.Load()
		processed, processErr := worker.ProcessOnce(ctx, "stage7")
		if lostCompletion {
			if !processed || !errors.Is(processErr, errWorkflowCompletionLost) {
				t.Fatalf("expected lost queue acknowledgement: processed=%t err=%v", processed, processErr)
			}
			if _, err := db.ExecContext(ctx, `UPDATE jobs SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, queued.Data.Job.JobID); err != nil {
				t.Fatal(err)
			}
			// A new worker must reconcile FINALIZE before checking the changed head.
			replacement, err := execution.NewWorker(workerConfig)
			if err != nil {
				t.Fatal(err)
			}
			processed, processErr = replacement.ProcessOnce(ctx, "stage7-replacement")
		}
		if processErr != nil || !processed {
			t.Fatalf("worker: %t %v", processed, processErr)
		}
		w = request(admin, "GET", "/api/v1/jobs/"+string(queued.Data.Job.JobID), nil, "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil || queued.Data.Job.Status != want {
			t.Fatalf("job: %s", w.Body.String())
		}
		request(viewerID, "GET", "/api/v1/jobs/"+string(queued.Data.Job.JobID)+"/attempts", nil, "", 200)
		linked := request(admin, "GET", path, nil, "", 200)
		var linkedBody struct {
			Data struct {
				Request approval.Request `json:"request"`
			} `json:"data"`
		}
		if err := json.Unmarshal(linked.Body.Bytes(), &linkedBody); err != nil || linkedBody.Data.Request.JobID != queued.Data.Job.JobID {
			t.Fatalf("request lost job link: %s", linked.Body.String())
		}

		return queued.Data.Job
	}
	table := pgx.Identifier{schema, "stage7_items"}.Sanitize()
	a := create("A", "CREATE TABLE "+table+" (id bigint PRIMARY KEY);", "DROP TABLE "+table+";")
	e1 := run(a, contracts.DirectionApply, "", "", contracts.JobStatusSuccess)
	b := create("B", "ALTER TABLE "+table+" ADD COLUMN label text;", "ALTER TABLE "+table+" DROP COLUMN label;")
	e2 := run(b, contracts.DirectionApply, e1.ExecutionID, "", contracts.JobStatusSuccess)
	run(b, contracts.DirectionRollback, e2.ExecutionID, "", contracts.JobStatusSuccess)
	e4 := run(b, contracts.DirectionForward, e1.ExecutionID, e2.ExecutionID, contracts.JobStatusSuccess)
	c := create("C", "ALTER TABLE "+table+" ADD COLUMN active boolean;", "ALTER TABLE "+table+" DROP COLUMN active;")
	e5 := run(c, contracts.DirectionApply, e4.ExecutionID, "", contracts.JobStatusSuccess)
	for _, hide := range []bool{false, true} {
		w := request(viewerID, "GET", fmt.Sprintf("%s/history?hide_rollback=%t", base, hide), nil, "", 200)
		var history struct {
			Data struct {
				Events []struct {
					ExecutionID contracts.ExecutionID `json:"execution_id"`
				} `json:"events"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil {
			t.Fatal(err)
		}
		want := 5
		if hide {
			want = 3
		}
		if len(history.Data.Events) != want {
			t.Fatal(w.Body.String())
		}
		if hide && (history.Data.Events[0].ExecutionID != e1.ExecutionID || history.Data.Events[1].ExecutionID != e4.ExecutionID || history.Data.Events[2].ExecutionID != e5.ExecutionID) {
			t.Fatal("Hide rollback did not preserve exactly E1/E4/E5")
		}
	}
	if _, err := target.ExecContext(ctx, "INSERT INTO "+table+" (id, active) SELECT generate_series(1, 5), false"); err != nil {
		t.Fatal(err)
	}
	batchInput := definition.Input{Title: "Batch", UpSQL: "UPDATE " + table + " SET active=NOT active;", DownSQL: "UPDATE " + table + " SET active=false;", Mode: "BATCH", BatchPlan: json.RawMessage(fmt.Sprintf(`{"table_schema":%q,"table_name":"stage7_items","primary_key_column":"id","scope_where":"","batch_size":2}`, schema))}
	w := request(admin, "POST", base+"/migrations", batchInput, "", 201)
	var batchBody struct {
		Data struct {
			Migration definition.Definition `json:"migration"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &batchBody); err != nil {
		t.Fatal(err)
	}
	pauseBatch = true
	partial := run(batchBody.Data.Migration, contracts.DirectionApply, e5.ExecutionID, "", contracts.JobStatusPartial)
	if partial.CommittedBatches != 1 || partial.CommittedRows != 2 {
		t.Fatalf("partial progress: %+v", partial)
	}
	pauseBatch = false
	resumed := run(batchBody.Data.Migration, contracts.DirectionResume, e5.ExecutionID, partial.ExecutionID, contracts.JobStatusSuccess)
	if resumed.CommittedBatches != 3 || resumed.CommittedRows != 5 {
		t.Fatalf("resumed progress: %+v", resumed)
	}
	var changed int
	if err := target.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE active").Scan(&changed); err != nil || changed != 5 {
		t.Fatalf("batch row count: %d %v", changed, err)
	}
	activeHead, err := evidence.ActiveHead(ctx, connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertBatchHistory := func(executionID contracts.ExecutionID, jobID contracts.JobID, direction contracts.OperationDirection) {
		t.Helper()
		w := request(admin, "GET", base+"/history", nil, "", 200)
		var body struct {
			Data struct {
				Events []struct {
					ExecutionID contracts.ExecutionID        `json:"execution_id"`
					JobID       contracts.JobID              `json:"job_id"`
					Direction   contracts.OperationDirection `json:"direction"`
					SQL         string                       `json:"executed_sql"`
					Status      contracts.JobStatus          `json:"status"`
				} `json:"events"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		foundSuccess, foundSQL := false, false
		for _, event := range body.Data.Events {
			if event.ExecutionID != executionID {
				continue
			}
			if event.SQL != "" {
				if !strings.Contains(event.SQL, "batch_recovery_rows") || !strings.Contains(event.SQL, "SET active=NOT active") {
					t.Fatalf("batch audit lost actual scoped SQL: %+v", event)
				}
				foundSQL = true
			}
			if event.Status == contracts.JobStatusSuccess && event.JobID == jobID && event.Direction == direction {
				foundSuccess = true
			}
		}
		if !foundSuccess || !foundSQL {
			t.Fatalf("history lost successful recovery or attempted SQL for %s", executionID)
		}

	}
	assertBatchHistory(partial.ExecutionID, resumed.JobID, contracts.DirectionResume)
	run(batchBody.Data.Migration, contracts.DirectionRollback, activeHead.ExecutionID, "", contracts.JobStatusSuccess)
	origins, err := evidence.RollbackOrigins(ctx, connection.ID, batchBody.Data.Migration.Version)
	if err != nil || origins[batchBody.Data.Migration.ID] != partial.ExecutionID {
		t.Fatalf("resumed batch lost forward origin: %v, %v", origins, err)
	}
	// Forward can also stop partway; RESUME must retain its frozen execution.
	pauseBatch = true
	forwardPartial := run(batchBody.Data.Migration, contracts.DirectionForward, e5.ExecutionID, partial.ExecutionID, contracts.JobStatusPartial)
	pauseBatch = false
	forwardResumed := run(batchBody.Data.Migration, contracts.DirectionResume, e5.ExecutionID, forwardPartial.ExecutionID, contracts.JobStatusSuccess)
	assertBatchHistory(forwardPartial.ExecutionID, forwardResumed.JobID, contracts.DirectionResume)
	run(batchBody.Data.Migration, contracts.DirectionRollback, forwardPartial.ExecutionID, "", contracts.JobStatusSuccess)
	// Lose the queue acknowledgement after a full FORWARD commit, then reclaim.
	queue.loseNext.Store(true)
	forward := run(batchBody.Data.Migration, contracts.DirectionForward, e5.ExecutionID, forwardPartial.ExecutionID, contracts.JobStatusSuccess)
	assertBatchHistory(forward.ExecutionID, forward.JobID, contracts.DirectionForward)
	if err := target.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE active").Scan(&changed); err != nil || changed != 5 {
		t.Fatalf("forward/recovery repeated non-idempotent batch SQL: changed=%d err=%v", changed, err)
	}
	activeHead, err = evidence.ActiveHead(ctx, connection.ID)
	if err != nil || activeHead.ExecutionID != forward.ExecutionID || activeHead.UnresolvedReason != "" {
		t.Fatalf("head after forward/recovery = %+v, %v", activeHead, err)
	}
	failed := create("Failed", "ALTER TABLE "+table+" ADD COLUMN active boolean;", "SELECT 1;")
	run(failed, contracts.DirectionApply, activeHead.ExecutionID, "", contracts.JobStatusFailed)
	w = request(admin, "GET", base+"/history?hide_rollback=false", nil, "", 200)
	var failedHistory struct {
		Data struct {
			Events []struct {
				MigrationID string              `json:"migration_id"`
				Status      contracts.JobStatus `json:"status"`
				SQL         string              `json:"executed_sql"`
			} `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &failedHistory); err != nil {
		t.Fatal(err)
	}
	foundFailed := false
	for _, event := range failedHistory.Data.Events {
		if event.MigrationID == failed.ID && event.Status == contracts.JobStatusFailed && event.SQL == failed.UpSQL {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatal("failed attempt missing from all-attempt history")
	}
	request(admin, "PATCH", base+"/migrations/"+failed.ID, map[string]any{"expected_revision": 1, "title": "Replace SQL", "up_sql": "SELECT 2", "down_sql": "SELECT 3", "mode": "NORMAL"}, "", 409)
	request(viewerID, "POST", base+"/migrations", definition.Input{Title: "Forbidden", UpSQL: "SELECT 1", DownSQL: "SELECT 2", Mode: "NORMAL", BatchPlan: json.RawMessage(`{}`)}, "", 403)

	// A failed immutable version leaves a gap. Its replacement must remain
	// discoverable by the SPA after rollback, even though it is above head+1.
	replacement := create("Replacement", "ALTER TABLE "+table+" ADD COLUMN corrected boolean;", "ALTER TABLE "+table+" DROP COLUMN corrected;")
	applied := run(replacement, contracts.DirectionApply, activeHead.ExecutionID, "", contracts.JobStatusSuccess)
	run(replacement, contracts.DirectionRollback, applied.ExecutionID, "", contracts.JobStatusSuccess)
	w = request(admin, "GET", base+"/history", nil, "", 200)
	var afterRollback struct {
		Data struct {
			Origins map[string]contracts.ExecutionID `json:"rollback_origins"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &afterRollback); err != nil {
		t.Fatal(err)
	}
	if afterRollback.Data.Origins[replacement.ID] != applied.ExecutionID {
		t.Fatalf("replacement forward origin missing after failed version: %s", w.Body.String())
	}
	run(replacement, contracts.DirectionForward, activeHead.ExecutionID, applied.ExecutionID, contracts.JobStatusSuccess)
	activeHead, err = evidence.ActiveHead(ctx, connection.ID)
	if err != nil {
		t.Fatal(err)
	}

	// A failed up execution can be forwarded using its immutable revision,
	// after its external dependency is repaired. Every retry gets fresh review.
	retryTable := pgx.Identifier{schema, "stage2_retry_items"}.Sanitize()
	dependency := pgx.Identifier{schema, "stage2_dependency"}.Sanitize()
	retry := create("Retry after failure", "CREATE TABLE "+retryTable+" AS SELECT id FROM "+dependency+";", "DROP TABLE "+retryTable+";")
	retryFailed := run(retry, contracts.DirectionApply, activeHead.ExecutionID, "", contracts.JobStatusFailed)
	w = request(viewerID, "GET", base+"/history?hide_rollback=true", nil, "", 200)
	var failedOrigins struct {
		Data struct {
			Origins map[string]contracts.ExecutionID `json:"failed_forward_origins"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &failedOrigins); err != nil || failedOrigins.Data.Origins[retry.ID] != retryFailed.ExecutionID {
		t.Fatalf("failed origin not exposed: %s", w.Body.String())
	}
	if _, err := target.ExecContext(ctx, "CREATE TABLE "+dependency+"(id bigint); INSERT INTO "+dependency+" VALUES(1);"); err != nil {
		t.Fatal(err)
	}
	retried := run(retry, contracts.DirectionForward, activeHead.ExecutionID, retryFailed.ExecutionID, contracts.JobStatusSuccess)
	if retried.ExecutionID == retryFailed.ExecutionID {
		t.Fatal("manual forward reused the failed execution")
	}
	run(retry, contracts.DirectionRollback, retried.ExecutionID, "", contracts.JobStatusSuccess)
	w = request(viewerID, "GET", base+"/history?hide_rollback=true", nil, "", 200)
	var retryHistory struct {
		Data struct {
			Events []struct {
				ExecutionID contracts.ExecutionID `json:"execution_id"`
				Status      contracts.JobStatus   `json:"status"`
				SQL         string                `json:"executed_sql"`
			} `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &retryHistory); err != nil {
		t.Fatal(err)
	}
	foundFailure := false
	for _, event := range retryHistory.Data.Events {
		if event.ExecutionID == retried.ExecutionID {
			t.Fatal("successful retry was not hidden with its rollback")
		}
		if event.ExecutionID == retryFailed.ExecutionID && event.Status == contracts.JobStatusFailed && event.SQL == retry.UpSQL {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Fatal("forward or rollback overwrote failed SQL history")
	}
	request(admin, "PATCH", base+"/migrations/"+retry.ID, map[string]any{"expected_revision": 1, "title": "Changed SQL", "up_sql": "SELECT 2", "down_sql": "SELECT 3", "mode": "NORMAL"}, "", 409)

	baselineRecords := map[bool]map[string]bool{}
	for _, hide := range []bool{false, true} {
		w := request(viewerID, "GET", fmt.Sprintf("%s/history?hide_rollback=%t", base, hide), nil, "", 200)
		var body struct {
			Data struct {
				Events []struct {
					RecordID string `json:"record_id"`
				} `json:"events"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		baselineRecords[hide] = map[string]bool{}
		for _, e := range body.Data.Events {
			baselineRecords[hide][e.RecordID] = true
		}
	}
	insertHistory := func(executionID, migrationID, direction, origin string, at time.Time) {
		t.Helper()
		_, err := target.ExecContext(ctx, `INSERT INTO if3110_platform.migration_history_v2(execution_id,job_id,request_id,migration_id,revision_id,version,direction,mode,executed_sql,plan_checksum,actor_id,reverts_execution_id,committed_at) VALUES($1,'paging-job','paging-request',$2,'paging:1',$7,$3,'NORMAL','SELECT 1','paging-checksum',$4,$5,$6)`, executionID, migrationID, direction, string(admin), origin, at, activeHead.Version+1)
		if err != nil {
			t.Fatal(err)
		}
	}
	pageBase := time.Now().UTC().Add(time.Hour)
	insertHistory("paging-original", "9001", "APPLY", "", pageBase)
	for i := 1; i <= 55; i++ {
		insertHistory(fmt.Sprintf("paging-noise-%02d", i), "9002", "APPLY", "", pageBase.Add(time.Duration(i)*time.Second))
	}
	insertHistory("paging-rollback", "9001", "ROLLBACK", "paging-original", pageBase.Add(time.Minute))
	for _, hide := range []bool{false, true} {
		cursor := ""
		seen := map[string]bool{}
		for pageNo := 0; pageNo < 3; pageNo++ {
			path := fmt.Sprintf("%s/history?hide_rollback=%t", base, hide)
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			w := request(viewerID, "GET", path, nil, "", 200)
			var body struct {
				Data struct {
					Events []struct {
						ExecutionID contracts.ExecutionID `json:"execution_id"`
						RecordID    string                `json:"record_id"`
					} `json:"events"`
					NextCursor string `json:"next_cursor"`
					Head       struct {
						ExecutionID contracts.ExecutionID `json:"execution_id"`
					} `json:"active_head"`
					Origins map[string]contracts.ExecutionID `json:"rollback_origins"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Data.Events) > 50 || body.Data.Head.ExecutionID != activeHead.ExecutionID || body.Data.Origins["9001"] != "paging-original" {
				t.Fatalf("paging metadata changed: %s", w.Body.String())
			}
			for _, e := range body.Data.Events {
				if seen[e.RecordID] {
					t.Fatalf("duplicate event %s", e.RecordID)
				}
				if hide && (e.ExecutionID == "paging-original" || e.ExecutionID == "paging-rollback") {
					t.Fatal("cross-page rollback pair visible")
				}
				seen[e.RecordID] = true
			}
			cursor = body.Data.NextCursor
			if cursor == "" {
				break
			}
		}
		want := len(baselineRecords[hide]) + 57
		if hide {
			want -= 2
		}
		for recordID := range baselineRecords[hide] {
			if !seen[recordID] {
				t.Fatalf("pagination lost %s", recordID)
			}
		}
		if len(seen) != want || cursor != "" {
			t.Fatalf("paging count=%d want=%d; cursor=%q", len(seen), want, cursor)
		}
	}
	if err := p.SetGrant(ctx, admin, groups[viewerID], connection.ID, contracts.AccessNone); err != nil {
		t.Fatal(err)
	}
	request(viewerID, "GET", base+"/history", nil, "", 401)
}
