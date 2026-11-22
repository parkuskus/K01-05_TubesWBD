package approval_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/internal/approval"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/definition"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/platform"
	"if3110.local/db-platform/internal/telemetry"
)

// This entry point runs in a separate OS process. It uses the same production
// services and worker wiring as cmd/worker, without reading .env or adding a
// production fault flag. The parent controls only external TCP transport/signals.
func TestReliabilityWorkerProcess(t *testing.T) {
	if os.Getenv("F11_WORKER_CHILD") != "1" {
		return
	}
	cfg, err := pgx.ParseConfig(os.Getenv("F11_PLATFORM_DSN"))
	if err != nil || cfg.Database != "platform_test" || !drillLoopback(cfg.Host) {
		t.Fatal("child requires disposable loopback platform_test")
	}
	port, err := strconv.Atoi(os.Getenv("F11_PLATFORM_PORT"))
	if err != nil || port < 1 || port > 65535 || !strings.HasPrefix(os.Getenv("F11_PLATFORM_SCHEMA"), "approval_test_") {
		t.Fatal("invalid child fixture location")
	}
	cfg.Host, cfg.Port = "127.0.0.1", uint16(port)
	cfg.RuntimeParams["search_path"] = os.Getenv("F11_PLATFORM_SCHEMA")
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	p := platform.NewService(db)
	manager, err := database.NewManager(db, p, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	definitions, err := definition.NewService(db, p)
	if err != nil {
		t.Fatal(err)
	}
	approvals, err := approval.NewService(db, p, definitions)
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewPostgresJobStore(db)
	gates := execution.NewPostgresGateStore(db)
	batch := execution.NewBatchExecutor(gates, store).WithBoundaryRevalidator(approvals)
	if value := os.Getenv("F11_PAUSE_AFTER"); value != "" {
		after, err := strconv.Atoi(value)
		if err != nil || after < 1 {
			t.Fatal("invalid fixture pause boundary")
		}
		batch.WithPauseChecker(func(_ context.Context, _ contracts.JobID, next int) bool { return next > after })
	}
	logger := telemetry.NewLogger(os.Stdout)
	slog.SetDefault(logger)
	worker, err := execution.NewWorker(execution.WorkerConfig{WorkerID: "process-drill", Concurrency: 1, Queue: store, ConnProvider: manager, HeadReader: execution.TargetHeadReader{}, Revalidator: approvals, Executor: execution.NewRecoveryExecutor(execution.NewModeDispatchExecutor(execution.NewOrdinaryExecutor(), batch), gates), LeaseDuration: 2 * time.Second, HeartbeatInterval: 200 * time.Millisecond, ExecutionTimeout: 5 * time.Minute, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := worker.ProcessOnce(context.Background(), "process-drill"); err != nil || !processed {
		t.Fatalf("child ProcessOnce: processed=%t error=%v", processed, err)
	}
}

type drillChild struct {
	command *exec.Cmd
	done    chan error
	log     string
}

func startDrillChild(t *testing.T, m *policyMatrix, proxy *pgFaultProxy, label string, pauseAfter ...int) *drillChild {
	t.Helper()
	var schema string
	if err := m.db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), label+".jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReliabilityWorkerProcess$", "-test.v")
	cmd.Env = []string{"F11_WORKER_CHILD=1", "F11_PLATFORM_DSN=" + os.Getenv("PLATFORM_TEST_DATABASE_URL"), "F11_PLATFORM_PORT=" + strconv.Itoa(proxy.port()), "F11_PLATFORM_SCHEMA=" + schema, "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LC_ALL=C"}
	if len(pauseAfter) > 0 {
		cmd.Env = append(cmd.Env, "F11_PAUSE_AFTER="+strconv.Itoa(pauseAfter[0]))
	}
	cmd.Stdout, cmd.Stderr = file, file
	if err := cmd.Start(); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	child := &drillChild{command: cmd, done: make(chan error, 1), log: path}
	go func() { err := cmd.Wait(); _ = file.Close(); child.done <- err; close(child.done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-child.done:
		case <-time.After(10 * time.Second):
			t.Error("worker child did not exit")
		}
	})
	return child
}

func (c *drillChild) wait(t *testing.T, wantFailure bool) {
	t.Helper()
	select {
	case err := <-c.done:
		if (err != nil) != wantFailure {
			data, _ := os.ReadFile(c.log)
			t.Fatalf("worker exit %v; failure expected=%t\n%s", err, wantFailure, data)
		}
	case <-time.After(5 * time.Minute):
		_ = c.command.Process.Kill()
		t.Fatal("worker child timed out")
	}
}

func waitDrill(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("drill condition timed out")
}

func newProcessDrill(t *testing.T, rows int) (*policyMatrix, *pgFaultProxy, *pgFaultProxy) {
	t.Helper()
	m := newPolicyMatrix(t)
	ctx := context.Background()
	targetConfig, err := pgx.ParseConfig(os.Getenv("TARGET_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	platformConfig, err := pgx.ParseConfig(os.Getenv("PLATFORM_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*pgx.ConnConfig{targetConfig, platformConfig} {
		if !drillLoopback(cfg.Host) || cfg.TLSConfig != nil {
			t.Fatal("wire drills require explicit loopback TCP sslmode=disable fixture URLs")
		}
	}
	targetProxy := newPGFaultProxy(t, net.JoinHostPort(targetConfig.Host, strconv.Itoa(int(targetConfig.Port))))
	platformProxy := newPGFaultProxy(t, net.JoinHostPort(platformConfig.Host, strconv.Itoa(int(platformConfig.Port))))
	role := pgx.Identifier{"drill_" + strings.TrimPrefix(m.schema, "target_approval_test_")}.Sanitize()
	if _, err := m.target.ExecContext(ctx, `CREATE ROLE `+role+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD 'disposable-process-drill'; GRANT `+role+` TO `+pgx.Identifier{targetConfig.User}.Sanitize()+`; GRANT CREATE ON DATABASE `+pgx.Identifier{targetConfig.Database}.Sanitize()+` TO `+role+`; GRANT USAGE ON SCHEMA `+pgx.Identifier{m.schema}.Sanitize()+` TO `+role+`; GRANT SELECT,UPDATE ON `+m.table+` TO `+role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.manager.Close()
		if _, err := m.target.ExecContext(context.Background(), `DROP OWNED BY `+role+` CASCADE; DROP ROLE `+role); err != nil {
			t.Error(err)
		}
	})
	if rows != 4 {
		if _, err := m.target.ExecContext(ctx, `TRUNCATE `+m.table+`; INSERT INTO `+m.table+` SELECT generate_series(1,`+strconv.Itoa(rows)+`),0; ANALYZE `+m.table); err != nil {
			t.Fatal(err)
		}
	}
	password := "disposable-process-drill"
	m.input.Host, m.input.Port, m.input.Username, m.input.Password = "127.0.0.1", targetProxy.port(), strings.Trim(role, `"`), &password
	if _, err := m.manager.Update(ctx, m.users[0], m.databaseID, m.input); err != nil {
		t.Fatal(err)
	}
	return m, targetProxy, platformProxy
}

func drillLoopback(host string) bool {
	return host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

type drillState struct {
	JobStatus  contracts.JobStatus             `json:"job_status"`
	Rows       int                             `json:"rows"`
	Zero       int                             `json:"zero"`
	One        int                             `json:"one"`
	Sum        int64                           `json:"sum"`
	Proofs     int                             `json:"proofs"`
	DownProofs int                             `json:"down_proofs"`
	ScopeRows  int                             `json:"scope_rows"`
	Head       contracts.ActiveHeadState       `json:"head"`
	Checkpoint execution.BatchCheckpointRecord `json:"checkpoint"`
}

func observeDrill(t *testing.T, m *policyMatrix, job jobs.Job, origin contracts.ExecutionID) drillState {
	t.Helper()
	ctx := context.Background()
	current, err := m.store.GetByID(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	state := drillState{JobStatus: current.Status}
	if err := m.target.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE value=0),count(*) FILTER(WHERE value=1),sum(value) FROM `+m.table).Scan(&state.Rows, &state.Zero, &state.One, &state.Sum); err != nil {
		t.Fatal(err)
	}
	if err := m.target.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE phase='BATCH_DOWN') FROM if3110_platform.execution_commits`).Scan(&state.Proofs, &state.DownProofs); err != nil {
		t.Fatal(err)
	}
	conn, err := m.target.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	state.Head, err = execution.ReadActiveHead(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if job.Mode == contracts.ModeBatch {
		state.Checkpoint, _, err = execution.ReadBatchCheckpoint(ctx, conn, origin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.target.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.batch_scope_rows WHERE execution_id=$1`, origin).Scan(&state.ScopeRows); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func checkDrillAudit(t *testing.T, m *policyMatrix, job jobs.Job, proofReplay bool, firstBefore string) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	var raw string
	if err := m.db.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(h) ORDER BY attempt_no)::text FROM migration_attempt_history h WHERE job_id=$1`, job.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var audit []struct {
		ID         string `json:"attempt_id"`
		Status     string `json:"status"`
		SQL        string `json:"executed_sql"`
		Statements []struct {
			Query      string `json:"query"`
			Parameters []any  `json:"parameters"`
		} `json:"statements"`
		Snapshot struct {
			Plan contracts.ExecutionPlan `json:"plan"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(raw), &audit); err != nil {
		t.Fatal(err)
	}
	if len(audit) < 2 || audit[0].Status != "UNKNOWN" || audit[len(audit)-1].Status != "SUCCESS" || audit[0].SQL == "" {
		t.Fatalf("lost crash/uncertain SQL audit: %s", raw)
	}
	for _, entry := range audit {
		if entry.Snapshot.Plan != job.Plan {
			t.Fatal("recovery changed approved audit snapshot")
		}
	}
	last := audit[len(audit)-1]
	for _, middle := range audit[1 : len(audit)-1] {
		if middle.SQL != "" || len(middle.Statements) != 0 || middle.Status != "FAILED" {
			t.Fatal("unavailable target fabricated SQL or success")
		}
	}
	if proofReplay && (last.SQL != "" || len(last.Statements) != 0) {
		t.Fatal("proof-only reconciliation fabricated a new SQL dispatch")
	}
	if !proofReplay && (last.SQL == "" || len(last.Statements) == 0) {
		t.Fatal("real retry lost its SQL dispatch")
	}
	if job.Mode == contracts.ModeBatch {
		var committed int
		if err := m.target.QueryRowContext(ctx, `SELECT committed_batches FROM if3110_platform.batch_checkpoints WHERE execution_id=$1`, job.Plan.OriginExecutionID).Scan(&committed); err != nil {
			t.Fatal(err)
		}
		if len(audit[0].Statements) != 1 || len(last.Statements) != committed-1 {
			t.Fatal("reverse retry repeated or skipped SQL dispatches")
		}
		statements := append(audit[0].Statements, last.Statements...)
		for i, stmt := range statements {
			if len(stmt.Parameters) != 2 || stmt.Parameters[0] != string(job.Plan.OriginExecutionID) || stmt.Parameters[1] != float64(committed-i) {
				t.Fatal("reverse SQL did not continue in checkpoint order")
			}
		}
	}
	if firstBefore != "" {
		var after string
		if err := m.db.QueryRowContext(ctx, `SELECT to_jsonb(h)::text FROM migration_attempt_history h WHERE attempt_id=$1`, audit[0].ID).Scan(&after); err != nil || after != firstBefore {
			t.Fatal("recovery overwrote the first finalized attempt", err)
		}
	}
	for _, query := range []string{`UPDATE migration_attempt_history SET executed_sql='tampered' WHERE attempt_id=$1`, `DELETE FROM migration_attempt_sql WHERE attempt_id=$1`} {
		_, err := m.db.ExecContext(ctx, query, audit[0].ID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
			t.Fatalf("crash audit became mutable: %v", err)
		}
	}
	return json.RawMessage(raw)
}

func TestPostgresReliabilityProcessDrills(t *testing.T) {
	for _, scenario := range []string{"platform_outage_after_commit", "commit_cut_without_proof", "commit_ack_cut_with_proof", "reverse_compensation_sigkill", "partial_compensation_sigkill"} {
		t.Run(scenario, func(t *testing.T) {
			started := time.Now()
			reverse := strings.Contains(scenario, "compensation_sigkill")
			partial := scenario == "partial_compensation_sigkill"
			rows, batchSize := 4, 2
			if partial {
				batchSize = 1
			}
			if value := os.Getenv("F11_RECOVERY_ROWS"); value != "" {
				parsed, err := strconv.Atoi(value)
				if err != nil || parsed < 1_000_000 || parsed > 2_000_000 || parsed%10_000 != 0 {
					t.Fatal("F11_RECOVERY_ROWS must be 1000000..2000000, a multiple of 10000, on an explicitly disposable fixture")
				}
				rows, batchSize = parsed, 10_000
			}
			m, targetProxy, platformProxy := newProcessDrill(t, rows)
			ctx := context.Background()
			input := definition.Input{Title: "Reviewed process drill", UpSQL: "UPDATE " + m.table + " SET value=value+1;", DownSQL: "UPDATE " + m.table + " SET value=value-1;", Mode: "NORMAL"}
			if reverse {
				input.Mode = "BATCH"
				input.BatchPlan = []byte(fmt.Sprintf(`{"table_schema":%q,"table_name":"items","primary_key_column":"id","scope_where":"","batch_size":%d}`, m.schema, batchSize))
			}
			d, err := m.definitions.Create(ctx, m.users[0], m.databaseID, input)
			if err != nil {
				t.Fatal(err)
			}
			job := m.enqueue(t, m.approve(t, m.submit(t, d, "")))
			origin := job.ExecutionID
			var initial *drillChild
			if reverse {
				if partial {
					initial = startDrillChild(t, m, platformProxy, "apply", rows/batchSize-1)
				} else {
					initial = startDrillChild(t, m, platformProxy, "apply")
				}
				initial.wait(t, false)
				direction, head, boundOrigin := contracts.DirectionRollback, string(origin), ""
				if partial {
					direction, head, boundOrigin = contracts.DirectionCompensate, "", string(origin)
				}
				r, err := m.service.SubmitWithOrigin(ctx, m.users[0], m.databaseID, d.ID, d.Revision, direction, head, boundOrigin)
				if err != nil {
					t.Fatal(err)
				}
				job = m.enqueue(t, m.approve(t, r))
			}
			hit, release := make(chan struct{}), make(chan struct{})
			var fired atomic.Bool
			t.Cleanup(func() { close(release) })
			targetProxy.arm(func(front bool, kind byte, body []byte) bool {
				before := scenario == "commit_cut_without_proof" && front && kind == 'Q' && strings.EqualFold(strings.TrimSpace(strings.TrimRight(string(body), "\x00")), "commit")
				after := scenario != "commit_cut_without_proof" && !front && kind == 'C' && string(body) == "COMMIT\x00"
				if !(before || after) || !fired.CompareAndSwap(false, true) {
					return true
				}
				if scenario == "platform_outage_after_commit" {
					platformProxy.outage(true)
				}
				close(hit)
				if reverse {
					<-release
					return false
				}
				return scenario == "platform_outage_after_commit"
			})
			first := startDrillChild(t, m, platformProxy, "interrupted")
			select {
			case <-hit:
			case err := <-first.done:
				data, _ := os.ReadFile(first.log)
				t.Fatalf("worker exited before COMMIT fault: %v\n%s", err, data)
			case <-time.After(4 * time.Minute):
				t.Fatal("target COMMIT fault boundary not reached")
			}
			if reverse {
				locked, err := m.target.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				lock, err := execution.AcquireTargetSessionLock(ctx, locked)
				if !errors.Is(err, execution.ErrTargetLockBusy) {
					if lock != nil {
						_ = lock.Release(ctx)
					}
					t.Fatal("another session entered while killed worker was still alive", err)
				}
				_ = locked.Close()
				if err := first.command.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			}
			first.wait(t, reverse || scenario == "platform_outage_after_commit")
			platformProxy.outage(false)
			before := observeDrill(t, m, job, origin)
			if scenario == "commit_cut_without_proof" {
				if before.JobStatus != contracts.JobStatusUnknown || before.Proofs != 0 || before.Sum != 0 || before.Head.ExecutionID != "" {
					t.Fatalf("cut COMMIT unexpectedly committed: %+v", before)
				}
			} else if reverse {
				if before.Head.UnresolvedReason != contracts.GateReasonPartiallyReverted || before.Head.UnresolvedExecutionID != origin {
					t.Fatalf("committed reverse checkpoint did not atomically protect the target gate: %+v", before)
				}
				if before.JobStatus != contracts.JobStatusRunning || before.Checkpoint.CompensatedBatches != 1 || before.Checkpoint.LastCompensatedBatch != before.Checkpoint.CommittedBatches || before.One != (before.Checkpoint.CommittedBatches-1)*batchSize || before.Zero != rows-before.One || before.ScopeRows != rows || before.Checkpoint.TotalRows != int64(rows) {
					t.Fatalf("kill lost reverse checkpoint: %+v", before)
				}
			} else if before.Proofs != 1 || before.One != rows || before.Head.ExecutionID != origin {
				t.Fatalf("committed target evidence missing: %+v", before)
			}
			var firstBefore sql.NullString
			if err := m.db.QueryRowContext(ctx, `SELECT (SELECT to_jsonb(h)::text FROM migration_attempt_history h WHERE job_id=$1 ORDER BY attempt_no LIMIT 1)`, job.ID).Scan(&firstBefore); err != nil {
				t.Fatal(err)
			}
			var unavailable *drillChild
			if scenario == "commit_ack_cut_with_proof" {
				targetProxy.outage(true)
				unavailable = startDrillChild(t, m, platformProxy, "unavailable")
				unavailable.wait(t, false)
				current, err := m.store.GetByID(ctx, job.ID)
				gate, exists, gateErr := m.gates.GetGate(ctx, m.databaseID)
				if err != nil || current.Status != contracts.JobStatusUnknown || current.CompletedAt != nil || !exists || gateErr != nil || gate.Reason != contracts.GateReasonUnknown {
					t.Fatalf("unreadable proof became terminal/unblocked: %+v %+v %v %v", current, gate, err, gateErr)
				}
				targetProxy.outage(false)
			}
			waitDrill(t, func() bool {
				current, err := m.store.GetByID(ctx, job.ID)
				return err == nil && current.AvailableAt.Before(time.Now()) && (current.Status != contracts.JobStatusRunning || current.LeaseExpiresAt != nil && current.LeaseExpiresAt.Before(time.Now()))
			})
			replacement := startDrillChild(t, m, platformProxy, "replacement")
			replacement.wait(t, false)
			after := observeDrill(t, m, job, origin)
			if after.JobStatus != contracts.JobStatusSuccess || after.Head.UnresolvedReason != "" {
				t.Fatalf("replacement failed recovery: %+v", after)
			}
			gate, exists, err := m.gates.GetGate(ctx, m.databaseID)
			if err != nil || exists {
				t.Fatalf("recovery left gate: %+v %v", gate, err)
			}
			if reverse {
				if after.Sum != 0 || after.Zero != rows || after.DownProofs != before.Checkpoint.CommittedBatches || after.Checkpoint.CompensatedBatches != after.Checkpoint.CommittedBatches || after.Head.ExecutionID != "" || after.ScopeRows != before.ScopeRows || after.Checkpoint.LastCursor != before.Checkpoint.LastCursor {
					t.Fatalf("reverse batches repeated or lost: %+v", after)
				}
			} else if after.Proofs != 1 || after.One != rows || after.Sum != int64(rows) || after.Head.ExecutionID != origin {
				t.Fatalf("ordinary SQL double-applied: %+v", after)
			}
			audit := checkDrillAudit(t, m, job, scenario == "platform_outage_after_commit" || scenario == "commit_ack_cut_with_proof", firstBefore.String)
			evidence, _ := json.Marshal(struct {
				Scenario      string                `json:"scenario"`
				Origin        contracts.ExecutionID `json:"origin"`
				BatchSize     int                   `json:"batch_size"`
				DurationMS    int64                 `json:"duration_ms"`
				Before, After drillState
				Audit         json.RawMessage `json:"audit"`
			}{scenario, origin, batchSize, time.Since(started).Milliseconds(), before, after, audit})
			t.Logf("process drill evidence: %s", evidence)
			if directory := os.Getenv("F11_EVIDENCE_DIR"); directory != "" {
				if err := os.MkdirAll(directory, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, scenario+".json"), evidence, 0600); err != nil {
					t.Fatal(err)
				}
				logs := []struct{ name, path string }{{"interrupted", first.log}, {"replacement", replacement.log}}
				if initial != nil {
					logs = append(logs, struct{ name, path string }{"apply", initial.log})
				}
				if unavailable != nil {
					logs = append(logs, struct{ name, path string }{"unavailable", unavailable.log})
				}
				for _, log := range logs {
					data, err := os.ReadFile(log.path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(directory, scenario+"-"+log.name+".jsonl"), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}
