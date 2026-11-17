package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/approval"
	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/definition"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/platform"
)

// The subprocess uses the real cmd/worker entrypoint, without an executor stub
// or a production failpoint. Normal test runs simply return from this helper.
func TestWorkerProcessHelper(t *testing.T) {
	if os.Getenv("TERAS_WORKER_PROCESS_HELPER") == "1" {
		main()
	}
}

type processTargetReader struct{ db *sql.DB }

func (p processTargetReader) Pool(context.Context, contracts.DatabaseID) (*sql.DB, error) {
	return p.db, nil
}

type processFixture struct {
	t            *testing.T
	ctx          context.Context
	db, target   *sql.DB
	targetConfig *pgx.ConnConfig
	manager      *database.Manager
	definitions  *definition.Service
	approvals    *approval.Service
	evidence     *execution.TargetCommitEvidenceReader
	store        *jobs.PostgresJobStore
	actor        contracts.UserID
	group        contracts.GroupID
	connection   database.Connection
	input        database.ConnectionInput
	workerDSN    string
	name, table  string
}

func newProcessFixture(t *testing.T) *processFixture {
	t.Helper()
	platformDSN, targetDSN := os.Getenv("PLATFORM_TEST_DATABASE_URL"), os.Getenv("TARGET_TEST_DATABASE_URL")
	if platformDSN == "" || targetDSN == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL and TARGET_TEST_DATABASE_URL required for worker process drills")
	}
	platformConfig, err := pgx.ParseConfig(platformDSN)
	if err != nil {
		t.Fatal("invalid platform test DSN")
	}
	targetConfig, err := pgx.ParseConfig(targetDSN)
	if err != nil {
		t.Fatal("invalid target test DSN")
	}
	if !strings.Contains(platformConfig.Database, "_test") || !strings.Contains(targetConfig.Database, "_test") || platformConfig.Database == targetConfig.Database {
		t.Fatal("worker process drills require separate disposable test databases")
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := "worker_process_" + hex.EncodeToString(nonce[:])
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	admin := stdlib.OpenDB(*platformConfig)
	t.Cleanup(func() { _ = admin.Close() })
	quotedSchema := pgx.Identifier{name}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatal("cannot create worker process fixture schema")
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+quotedSchema+" CASCADE") })
	platformConfig.RuntimeParams["search_path"] = name
	db := stdlib.OpenDB(*platformConfig)
	t.Cleanup(func() { _ = db.Close() })
	target := stdlib.OpenDB(*targetConfig)
	t.Cleanup(func() { _ = target.Close() })
	if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = target.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
	})
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	login := auth.NewAuthenticator(db)
	if err := login.EnsureInitialAdmin(ctx, "ProcessAdmin", "process-fixture-password"); err != nil {
		t.Fatal(err)
	}
	actor, err := login.Authenticate(ctx, "ProcessAdmin", "process-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	p := platform.NewService(db)
	manager, err := database.NewManager(db, p, bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	input := database.ConnectionInput{Name: "Process target", Host: targetConfig.Host, Port: int(targetConfig.Port), Database: targetConfig.Database, Username: targetConfig.User, Password: &targetConfig.Password, SSLMode: "disable"}
	connection, err := manager.Create(ctx, actor, input)
	if err != nil {
		t.Fatal(err)
	}
	group, err := p.CreateGroup(ctx, actor, "Process editors")
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{p.SetMembership(ctx, actor, actor, group, true), p.SetGroupLeader(ctx, actor, group, actor), p.SetGrant(ctx, actor, group, connection.ID, contracts.AccessViewEdit)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	definitions, err := definition.NewService(db, p)
	if err != nil {
		t.Fatal(err)
	}
	approvals, err := approval.NewService(db, p, definitions)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := execution.NewTargetCommitEvidenceReader(processTargetReader{target})
	if err != nil {
		t.Fatal(err)
	}
	workerDSN := platformDSN
	if strings.Contains(workerDSN, "://") {
		u, err := url.Parse(workerDSN)
		if err != nil {
			t.Fatal("invalid platform test URI")
		}
		query := u.Query()
		query.Set("search_path", name)
		query.Set("application_name", name)
		u.RawQuery = query.Encode()
		workerDSN = u.String()
	} else {
		workerDSN += " search_path=" + name + " application_name=" + name
	}
	table := pgx.Identifier{"public", name}.Sanitize()
	if _, err := target.ExecContext(ctx, "CREATE TABLE "+table+" (id bigint PRIMARY KEY, value integer NOT NULL); INSERT INTO "+table+" SELECT generate_series(1,5),0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = target.ExecContext(context.Background(), "DROP TABLE "+table) })
	return &processFixture{t: t, ctx: ctx, db: db, target: target, targetConfig: targetConfig, manager: manager, definitions: definitions, approvals: approvals, evidence: evidence, store: jobs.NewPostgresJobStore(db), actor: actor, group: group, connection: connection, input: input, workerDSN: workerDSN, name: name, table: table}
}

func (f *processFixture) publish(mode contracts.ExecutionMode, increment int, head contracts.ExecutionID) jobs.Job {
	f.t.Helper()
	batchPlan := json.RawMessage(`{}`)
	if mode == contracts.ModeBatch {
		batchPlan = json.RawMessage(fmt.Sprintf(`{"table_schema":"public","table_name":%q,"primary_key_column":"id","scope_where":"","batch_size":2}`, f.name))
	}
	d, err := f.definitions.Create(f.ctx, f.actor, f.connection.ID, definition.Input{Title: "Process recovery", UpSQL: fmt.Sprintf("UPDATE %s SET value=value+%d;", f.table, increment), DownSQL: fmt.Sprintf("UPDATE %s SET value=value-%d;", f.table, increment), Mode: string(mode), BatchPlan: batchPlan})
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := f.approvals.Submit(f.ctx, f.actor, f.connection.ID, d.ID, d.Revision, contracts.DirectionApply, string(head))
	if err != nil {
		f.t.Fatal(err)
	}
	r, err = f.approvals.Approve(f.ctx, f.actor, r.ID, d.Revision, r.Round, f.group, r.Checksum)
	if err != nil {
		f.t.Fatal(err)
	}
	plan, err := f.approvals.Plan(f.ctx, f.actor, r.ID, f.evidence, contracts.ExecutionID("process-"+string(r.ID)))
	if err != nil {
		f.t.Fatal(err)
	}
	job, err := f.store.Publish(f.ctx, jobs.PublishInput{Plan: plan, IdempotencyKey: "process-" + string(r.ID)})
	if err != nil {
		f.t.Fatal(err)
	}
	return job
}

func (f *processFixture) wait(label string, check func() (bool, error)) {
	f.t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := check()
		if err != nil {
			f.t.Fatalf("%s: %v", label, err)
		}
		if ok {
			return
		}
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("timed out: %s", label)
		case <-ticker.C:
		}
	}
}

type workerProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (f *processFixture) startWorker(maxRetries string) *workerProcess {
	f.t.Helper()
	binary, err := os.Executable()
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestWorkerProcessHelper$")
	cmd.Dir = f.t.TempDir() // config.Load cannot read the developer's .env.
	cmd.Env = []string{"TERAS_WORKER_PROCESS_HELPER=1", "APP_ENV=test", "PLATFORM_DATABASE_URL=" + f.workerDSN, "CSRF_AUTH_KEY=" + strings.Repeat("01", 32), "DATABASE_CREDENTIAL_KEY=" + strings.Repeat("03", 32), "WORKER_ID=" + f.name, "WORKER_CONCURRENCY=1", "WORKER_POLL_INTERVAL=20ms", "JOB_LEASE_DURATION=10s", "JOB_HEARTBEAT_INTERVAL=3s", "JOB_MAX_RETRIES=" + maxRetries, "TARGET_EXECUTION_TIMEOUT=20s"}
	log, err := os.Create(filepath.Join(cmd.Dir, "worker.log"))
	if err != nil {
		f.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		f.t.Fatal(err)
	}
	process := &workerProcess{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); _ = log.Close(); close(process.done) }()
	f.t.Cleanup(func() { process.kill(f.t) })
	return process
}

func (p *workerProcess) kill(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}
	if err := p.cmd.Process.Kill(); err != nil {
		t.Error("kill fixture worker:", err)
	}
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Error("fixture worker did not exit after kill")
	}
}

func (f *processFixture) assertCommitted(job jobs.Job, value int) {
	f.t.Helper()
	f.wait("job SUCCESS", func() (bool, error) {
		current, err := f.store.GetByID(f.ctx, job.ID)
		return current.Status == contracts.JobStatusSuccess, err
	})
	var correct, proofs, history int
	if err := f.target.QueryRowContext(f.ctx, "SELECT count(*) FROM "+f.table+" WHERE value=$1", value).Scan(&correct); err != nil || correct != 5 {
		f.t.Fatalf("SQL repeated/lost: rows with value %d = %d, error=%v", value, correct, err)
	}
	phase := execution.CommitPhaseNormal
	if job.Mode == contracts.ModeBatch {
		phase = execution.CommitPhaseFinalize
		checkpoint, found, err := execution.ReadBatchCheckpoint(f.ctx, f.target, job.ExecutionID)
		if err != nil || !found || checkpoint.Phase != phase || checkpoint.CommittedBatches != 3 || checkpoint.CommittedRows != 5 {
			f.t.Fatalf("batch checkpoint after restart = %+v, found=%t error=%v", checkpoint, found, err)
		}
	}
	if err := f.target.QueryRowContext(f.ctx, `SELECT count(*) FROM if3110_platform.execution_commits WHERE execution_id=$1 AND phase=$2`, job.ExecutionID, phase).Scan(&proofs); err != nil {
		f.t.Fatal(err)
	}
	if err := f.target.QueryRowContext(f.ctx, `SELECT count(*) FROM if3110_platform.migration_history_v2 WHERE execution_id=$1`, job.ExecutionID).Scan(&history); err != nil || proofs != 1 || history != 1 {
		f.t.Fatalf("expected one proof/history: proof=%d history=%d error=%v", proofs, history, err)
	}
	head, err := execution.ReadActiveHead(f.ctx, f.target)
	if err != nil || head.ExecutionID != job.ExecutionID || head.UnresolvedReason != "" {
		f.t.Fatalf("head after recovery = %+v, %v", head, err)
	}
}
