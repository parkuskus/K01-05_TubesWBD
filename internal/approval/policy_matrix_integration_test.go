package approval_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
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
)

type policyMatrix struct {
	*approvalFixture
	target   *sql.DB
	manager  *database.Manager
	platform *platform.Service
	evidence contracts.CommitEvidenceReader
	store    *jobs.PostgresJobStore
	gates    *execution.PostgresGateStore
	input    database.ConnectionInput
	schema   string
	table    string
}

func newPolicyMatrix(t *testing.T) *policyMatrix {
	t.Helper()
	f := newApprovalFixture(t)
	dsn := os.Getenv("TARGET_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TARGET_TEST_DATABASE_URL to a dedicated target_test database")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || !strings.HasPrefix(cfg.Database, "target_test") {
		t.Fatal("use a disposable target_test database")
	}
	target := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = target.Close() })
	ctx := context.Background()
	var schema string
	if err := f.db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	schema = "target_" + schema
	quoted := pgx.Identifier{schema}.Sanitize()
	table := pgx.Identifier{schema, "items"}.Sanitize()
	if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE; CREATE SCHEMA `+quoted+`; CREATE TABLE `+table+`(id bigint PRIMARY KEY,value int NOT NULL); INSERT INTO `+table+` VALUES(1,0),(2,0),(3,0),(4,0)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE; DROP SCHEMA `+quoted+` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if _, err := f.db.ExecContext(ctx, `UPDATE users SET is_platform_admin=true WHERE id=$1`, f.users[0]); err != nil {
		t.Fatal(err)
	}
	f.grant(t, f.groups[0], f.users[0], f.users[1], contracts.AccessViewEdit)
	f.grant(t, f.groups[1], f.users[2], f.users[2], contracts.AccessViewOnly)
	p := platform.NewService(f.db)
	for _, group := range []contracts.GroupID{f.groups[0], f.groups[2]} {
		if err := p.SetMembership(ctx, f.users[0], f.users[3], group, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.SetGroupLeader(ctx, f.users[0], f.groups[2], f.users[3]); err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(f.db, p, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	password := cfg.Password
	if password == "" {
		password = "disposable-trust-password"
	}
	input := database.ConnectionInput{Name: "Matrix target", Host: cfg.Host, Port: int(cfg.Port), Database: cfg.Database, Username: cfg.User, SSLMode: "disable", Password: &password}
	if _, err := manager.Update(ctx, f.users[0], f.databaseID, input); err != nil {
		t.Fatal(err)
	}
	evidence, err := execution.NewTargetCommitEvidenceReader(manager)
	if err != nil {
		t.Fatal(err)
	}
	return &policyMatrix{approvalFixture: f, target: target, manager: manager, platform: p, evidence: evidence, store: jobs.NewPostgresJobStore(f.db), gates: execution.NewPostgresGateStore(f.db), input: input, schema: schema, table: table}
}

func (m *policyMatrix) create(t *testing.T, batch bool, up string) definition.Definition {
	t.Helper()
	input := definition.Input{Title: "Reviewed matrix migration", UpSQL: up, DownSQL: "SELECT 1;", Mode: "NORMAL"}
	if batch {
		input.Mode, input.DownSQL = "BATCH", "UPDATE "+m.table+" SET value=value-1;"
		input.BatchPlan = []byte(fmt.Sprintf(`{"table_schema":%q,"table_name":"items","primary_key_column":"id","scope_where":"","batch_size":2}`, m.schema))
	}
	d, err := m.definitions.Create(context.Background(), m.users[0], m.databaseID, input)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (m *policyMatrix) submit(t *testing.T, d definition.Definition, origin contracts.ExecutionID) approval.Request {
	t.Helper()
	head, err := m.evidence.ActiveHead(context.Background(), m.databaseID)
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.service.SubmitWithOrigin(context.Background(), m.users[0], m.databaseID, d.ID, d.Revision, contracts.DirectionApply, string(head.ExecutionID), string(origin))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (m *policyMatrix) approve(t *testing.T, r approval.Request) approval.Request {
	t.Helper()
	for _, requirement := range r.Requirements {
		var err error
		r, err = m.service.Approve(context.Background(), requirement.LeaderUserID, r.ID, r.Revision, r.Round, requirement.GroupID, r.Checksum)
		if err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (m *policyMatrix) enqueue(t *testing.T, r approval.Request) jobs.Job {
	t.Helper()
	plan, err := m.service.Plan(context.Background(), m.users[0], r.ID, m.evidence, contracts.ExecutionID("matrix-"+string(r.ID)))
	if err != nil {
		t.Fatal(err)
	}
	job, err := m.store.Publish(context.Background(), jobs.PublishInput{Plan: plan, IdempotencyKey: "matrix-" + string(r.ID)})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

type matrixBoundary func(context.Context, contracts.ExecutionPlan) error

func (f matrixBoundary) RevalidateAtBatchBoundary(ctx context.Context, plan contracts.ExecutionPlan) error {
	return f(ctx, plan)
}

func (m *policyMatrix) run(t *testing.T, job jobs.Job, boundary contracts.BatchBoundaryRevalidator, pause bool) jobs.Job {
	t.Helper()
	if boundary == nil {
		boundary = m.service
	}
	batch := execution.NewBatchExecutor(m.gates, m.store).WithBoundaryRevalidator(boundary).WithPauseChecker(func(_ context.Context, _ contracts.JobID, next int) bool { return pause && next > 1 })
	worker, err := execution.NewWorker(execution.WorkerConfig{WorkerID: "matrix", Queue: m.store, ConnProvider: m.manager, HeadReader: execution.TargetHeadReader{}, Revalidator: m.service, Executor: execution.NewRecoveryExecutor(execution.NewModeDispatchExecutor(execution.NewOrdinaryExecutor(), batch), m.gates)})
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := worker.ProcessOnce(context.Background(), "matrix"); err != nil || !processed {
		t.Fatalf("worker: %t %v", processed, err)
	}
	result, err := m.store.GetByID(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (m *policyMatrix) values(t *testing.T) string {
	t.Helper()
	var values string
	if err := m.target.QueryRow(`SELECT string_agg(value::text,',' ORDER BY id) FROM ` + m.table).Scan(&values); err != nil {
		t.Fatal(err)
	}
	return values
}

type policyMutation struct {
	name  string
	apply func(*policyMatrix) error
}

func policyMutations() []policyMutation {
	return []policyMutation{
		{"rename", func(m *policyMatrix) error {
			in := m.input
			in.Name, in.Password = "Renamed target", nil
			_, err := m.manager.Update(context.Background(), m.users[0], m.databaseID, in)
			return err
		}},
		{"credentials", func(m *policyMatrix) error {
			_, err := m.manager.Update(context.Background(), m.users[0], m.databaseID, m.input)
			return err
		}},
		{"grant_revoke", func(m *policyMatrix) error {
			return m.platform.SetGrant(context.Background(), m.users[0], m.groups[0], m.databaseID, contracts.AccessNone)
		}},
		{"grant_add", func(m *policyMatrix) error {
			return m.platform.SetGrant(context.Background(), m.users[0], m.groups[2], m.databaseID, contracts.AccessViewOnly)
		}},
		{"member_remove", func(m *policyMatrix) error {
			return m.platform.SetMembership(context.Background(), m.users[0], m.users[0], m.groups[0], false)
		}},
		{"member_add", func(m *policyMatrix) error {
			return m.platform.SetMembership(context.Background(), m.users[0], m.users[4], m.groups[0], true)
		}},
		{"leader_change", func(m *policyMatrix) error {
			return m.platform.SetGroupLeader(context.Background(), m.users[0], m.groups[0], m.users[3])
		}},
	}
}

func TestPostgresLivePolicyMutationStopsQueuedAndRunningBatches(t *testing.T) {
	for _, phase := range []string{"PENDING", "RUNNING"} {
		for _, mutation := range policyMutations() {
			t.Run(phase+"/"+mutation.name, func(t *testing.T) {
				m := newPolicyMatrix(t)
				d := m.create(t, true, "UPDATE "+m.table+" SET value=value+1;")
				r := m.approve(t, m.submit(t, d, ""))
				job := m.enqueue(t, r)
				apply := func() {
					t.Helper()
					if err := mutation.apply(m); err != nil {
						t.Fatal(err)
					}
				}
				var boundary contracts.BatchBoundaryRevalidator
				if phase == "PENDING" {
					apply()
				} else {
					boundary = matrixBoundary(func(ctx context.Context, plan contracts.ExecutionPlan) error {
						apply()
						return m.service.RevalidateAtBatchBoundary(ctx, plan)
					})
				}
				result := m.run(t, job, boundary, false)
				wantStatus, wantValues := contracts.JobStatusFailed, "0,0,0,0"
				if phase == "RUNNING" {
					wantStatus, wantValues = contracts.JobStatusPartial, "1,1,0,0"
				}
				if result.Status != wantStatus || m.values(t) != wantValues {
					t.Fatalf("mutation crossed the boundary: %+v values=%s", result, m.values(t))
				}
				if phase == "RUNNING" {
					if result.CommittedBatches != 1 || result.CommittedRows != 2 {
						t.Fatalf("lost checkpoint: %+v", result)
					}
					gate, exists, err := m.gates.GetGate(context.Background(), m.databaseID)
					if err != nil || !exists || gate.ExecutionID != job.ExecutionID || gate.Reason != contracts.GateReasonPartial {
						t.Fatalf("lost partial gate: %+v %v", gate, err)
					}
				} else {
					attempts, err := m.store.ListJobAttempts(context.Background(), job.ID)
					if err != nil || len(attempts) != 1 || attempts[0].ExecutedSQL != "" {
						t.Fatalf("stale job dispatched SQL: %+v %v", attempts, err)
					}
				}
				if result.Plan.PlanChecksum != job.Plan.PlanChecksum || result.Plan.UpSQL != d.UpSQL {
					t.Fatal("policy change mutated approved SQL/plan")
				}
				head, err := m.evidence.ActiveHead(context.Background(), m.databaseID)
				if err != nil || head.ExecutionID != "" || head.Version != 0 {
					t.Fatalf("stopped migration became head: %+v %v", head, err)
				}
			})
		}
	}
}

func TestPostgresPolicyMutationPreservesPartialAndUnknownGates(t *testing.T) {
	for _, reason := range []contracts.GateReason{contracts.GateReasonPartial, contracts.GateReasonUnknown} {
		for _, mutation := range policyMutations() {
			t.Run(string(reason)+"/"+mutation.name, func(t *testing.T) {
				m := newPolicyMatrix(t)
				ctx := context.Background()
				d := m.create(t, true, "UPDATE "+m.table+" SET value=value+1;")
				job := m.enqueue(t, m.approve(t, m.submit(t, d, "")))
				if reason == contracts.GateReasonPartial {
					if result := m.run(t, job, nil, true); result.Status != contracts.JobStatusPartial {
						t.Fatalf("not partial: %+v", result)
					}
				} else {
					// Negative admission fixture, not a network/COMMIT failure drill:
					// persist an unresolved job/gate without dispatching business SQL.
					claim, err := m.store.ClaimNextDue(ctx, "unknown-fixture", time.Minute)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := m.store.CompleteAttempt(ctx, jobs.CompleteAttemptInput{JobID: job.ID, AttemptID: claim.Attempt.ID, LeaseToken: claim.Job.LeaseToken, JobStatus: contracts.JobStatusUnknown, AttemptStatus: contracts.AttemptStatusUnknown, ErrorCode: "UNKNOWN_FIXTURE"}); err != nil {
						t.Fatal(err)
					}
					if err := execution.EnsureTargetSchemaV2OnExecer(ctx, m.target); err != nil {
						t.Fatal(err)
					}
					if err := execution.EnsureBatchSchemaOnExecer(ctx, m.target); err != nil {
						t.Fatal(err)
					}
					if err := execution.SetTargetMigrationGate(ctx, m.target, job.ExecutionID, reason); err != nil {
						t.Fatal(err)
					}
					if err := m.gates.SetGate(ctx, m.databaseID, job.ExecutionID, job.ID, reason, "negative admission fixture"); err != nil {
						t.Fatal(err)
					}
				}
				headBefore, err := m.evidence.ActiveHead(ctx, m.databaseID)
				if err != nil {
					t.Fatal(err)
				}
				review, err := m.service.SubmitWithOrigin(ctx, m.users[0], m.databaseID, d.ID, d.Revision, contracts.DirectionResume, string(headBefore.ExecutionID), string(job.ExecutionID))
				if err != nil {
					t.Fatal(err)
				}
				review = m.approve(t, review)
				var auditBefore, checkpointBefore, auditAfter, checkpointAfter string
				if err := m.db.QueryRowContext(ctx, `SELECT to_jsonb(h)::text FROM migration_attempt_history h WHERE job_id=$1`, job.ID).Scan(&auditBefore); err != nil {
					t.Fatal(err)
				}
				checkpointSQL := `SELECT COALESCE(jsonb_agg(to_jsonb(c))::text,'[]') FROM if3110_platform.batch_checkpoints c`
				if err := m.target.QueryRowContext(ctx, checkpointSQL).Scan(&checkpointBefore); err != nil {
					t.Fatal(err)
				}
				valuesBefore := m.values(t)
				if err := mutation.apply(m); err != nil {
					t.Fatal(err)
				}
				if _, err := m.service.Plan(ctx, m.users[0], review.ID, m.evidence, "stale-recovery"); err == nil {
					t.Fatal("recovery reused an approval from before the policy/connection change")
				}
				headAfter, err := m.evidence.ActiveHead(ctx, m.databaseID)
				if err != nil || headAfter != headBefore || m.values(t) != valuesBefore {
					t.Fatalf("policy mutation altered target state: %+v %+v %v", headBefore, headAfter, err)
				}
				gate, exists, err := m.gates.GetGate(ctx, m.databaseID)
				if err != nil || !exists || gate.ExecutionID != job.ExecutionID || gate.Reason != reason {
					t.Fatalf("policy mutation lost gate: %+v %v", gate, err)
				}
				if err := m.db.QueryRowContext(ctx, `SELECT to_jsonb(h)::text FROM migration_attempt_history h WHERE job_id=$1`, job.ID).Scan(&auditAfter); err != nil {
					t.Fatal(err)
				}
				if err := m.target.QueryRowContext(ctx, checkpointSQL).Scan(&checkpointAfter); err != nil {
					t.Fatal(err)
				}
				if auditAfter != auditBefore || checkpointAfter != checkpointBefore {
					t.Fatal("policy mutation changed immutable audit or recovery checkpoint")
				}
			})
		}
	}
}

func TestPostgresCorrectiveReviewRejectsStaleAndWrongOrigin(t *testing.T) {
	for _, scenario := range []string{"unapproved", "wrong_origin", "missing_origin", "stale_head", "stale_vote", "spoofed_leader", "policy_change", "sql_failure"} {
		t.Run(scenario, func(t *testing.T) {
			m := newPolicyMatrix(t)
			ctx := context.Background()
			original := m.create(t, true, "UPDATE "+m.table+" SET value=value+1;")
			partial := m.run(t, m.enqueue(t, m.approve(t, m.submit(t, original, ""))), nil, true)
			if partial.Status != contracts.JobStatusPartial {
				t.Fatalf("not partial: %+v", partial)
			}
			up := "UPDATE " + m.table + " SET value=0 WHERE value=1;"
			if scenario == "sql_failure" {
				up += " SELECT 1/0;"
			}
			corrective := m.create(t, false, up)
			origin := partial.ExecutionID
			if scenario == "wrong_origin" {
				origin = "another-execution"
			}
			if scenario == "missing_origin" {
				origin = ""
			}
			var r approval.Request
			if scenario == "stale_head" {
				var err error
				r, err = m.service.SubmitWithOrigin(ctx, m.users[0], m.databaseID, corrective.ID, corrective.Revision, contracts.DirectionApply, "stale-head", string(origin))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				r = m.submit(t, corrective, origin)
			}
			if scenario == "spoofed_leader" {
				if _, err := m.service.Approve(ctx, m.users[4], r.ID, r.Revision, r.Round, r.Requirements[0].GroupID, r.Checksum); !errors.Is(err, approval.ErrNotFound) {
					t.Fatalf("spoofed corrective leader: %v", err)
				}
			}
			if scenario == "stale_vote" {
				for _, vote := range []struct {
					revision, round int
					checksum        string
				}{{r.Revision + 1, r.Round, r.Checksum}, {r.Revision, r.Round + 1, r.Checksum}, {r.Revision, r.Round, strings.Repeat("a", 64)}} {
					_, err := m.service.Approve(ctx, r.Requirements[0].LeaderUserID, r.ID, vote.revision, vote.round, r.Requirements[0].GroupID, vote.checksum)
					if !errors.Is(err, approval.ErrStale) {
						t.Fatalf("stale corrective vote: %v", err)
					}
				}
			}
			if scenario == "policy_change" {
				if err := m.platform.SetMembership(ctx, m.users[0], m.users[4], m.groups[0], true); err != nil {
					t.Fatal(err)
				}
				if _, err := m.service.Approve(ctx, r.Requirements[0].LeaderUserID, r.ID, r.Revision, r.Round, r.Requirements[0].GroupID, r.Checksum); !errors.Is(err, approval.ErrStale) {
					t.Fatalf("policy-stale corrective approved: %v", err)
				}
			} else if scenario != "unapproved" && scenario != "stale_vote" && scenario != "spoofed_leader" {
				r = m.approve(t, r)
			}
			if scenario != "sql_failure" {
				if _, err := m.service.Plan(ctx, m.users[0], r.ID, m.evidence, "rejected-corrective"); err == nil {
					t.Fatal("invalid corrective planned")
				}
			} else {
				failed := m.run(t, m.enqueue(t, r), nil, false)
				if failed.Status != contracts.JobStatusFailed {
					t.Fatalf("corrective failure: %+v", failed)
				}
			}
			head, err := m.evidence.ActiveHead(ctx, m.databaseID)
			if err != nil || head.ExecutionID != "" || head.UnresolvedExecutionID != partial.ExecutionID || head.UnresolvedReason != contracts.GateReasonPartial || m.values(t) != "1,1,0,0" {
				t.Fatalf("rejected/failed corrective altered origin: %+v %v", head, err)
			}
			if scenario == "policy_change" {
				fresh := m.submit(t, corrective, partial.ExecutionID)
				if fresh.Round <= r.Round || fresh.Checksum == r.Checksum {
					t.Fatal("new corrective review reused the stale snapshot")
				}
				if _, err := m.service.Approve(ctx, fresh.Requirements[0].LeaderUserID, fresh.ID, r.Revision, r.Round, fresh.Requirements[0].GroupID, r.Checksum); !errors.Is(err, approval.ErrStale) {
					t.Fatalf("old vote approved a fresh corrective round: %v", err)
				}
				fixed := m.run(t, m.enqueue(t, m.approve(t, fresh)), nil, false)
				head, err = m.evidence.ActiveHead(ctx, m.databaseID)
				if err != nil || fixed.Status != contracts.JobStatusSuccess || head.ExecutionID != fixed.ExecutionID || head.UnresolvedReason != "" || m.values(t) != "0,0,0,0" {
					t.Fatalf("fresh corrective review did not recover: %+v %+v %v", fixed, head, err)
				}
			}
			if scenario == "sql_failure" {
				// A later corrective must review again, skip only the known failed
				// corrective version and commit before clearing the original gate.
				replacement := m.create(t, false, "UPDATE "+m.table+" SET value=0 WHERE value=1;")
				fixed := m.run(t, m.enqueue(t, m.approve(t, m.submit(t, replacement, partial.ExecutionID))), nil, false)
				head, err = m.evidence.ActiveHead(ctx, m.databaseID)
				if err != nil || fixed.Status != contracts.JobStatusSuccess || head.ExecutionID != fixed.ExecutionID || head.UnresolvedReason != "" || m.values(t) != "0,0,0,0" {
					t.Fatalf("reviewed corrective did not finish: %+v %+v %v", fixed, head, err)
				}
			}
		})
	}
}

func TestPostgresCredentialRotationRequiresNewRecoveryReview(t *testing.T) {
	m := newPolicyMatrix(t)
	ctx := context.Background()
	roleName := "rotation_" + strings.TrimPrefix(m.schema, "target_approval_test_")
	role := pgx.Identifier{roleName}.Sanitize()
	oldPassword, newPassword := "old-disposable-rotation-password", "new-disposable-rotation-password"
	if _, err := m.target.ExecContext(ctx, `CREATE ROLE `+role+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD 'old-disposable-rotation-password'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.manager.Close()
		if _, err := m.target.ExecContext(context.Background(), `DROP OWNED BY `+role+` CASCADE; DROP ROLE `+role); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgx.ParseConfig(os.Getenv("TARGET_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.target.ExecContext(ctx, `GRANT `+role+` TO `+pgx.Identifier{cfg.User}.Sanitize()+`; GRANT CREATE ON DATABASE `+pgx.Identifier{cfg.Database}.Sanitize()+` TO `+role+`; GRANT USAGE ON SCHEMA `+pgx.Identifier{m.schema}.Sanitize()+` TO `+role+`; GRANT SELECT,UPDATE ON `+m.table+` TO `+role); err != nil {
		t.Fatal(err)
	}
	m.input.Username, m.input.Password = roleName, &oldPassword
	if _, err := m.manager.Update(ctx, m.users[0], m.databaseID, m.input); err != nil {
		t.Fatal(err)
	}
	d := m.create(t, true, "UPDATE "+m.table+" SET value=value+1;")
	partial := m.run(t, m.enqueue(t, m.approve(t, m.submit(t, d, ""))), nil, true)
	if partial.Status != contracts.JobStatusPartial || m.values(t) != "1,1,0,0" {
		t.Fatalf("rotation fixture not partial: %+v", partial)
	}
	resume := func() approval.Request {
		t.Helper()
		r, err := m.service.SubmitWithOrigin(ctx, m.users[0], m.databaseID, d.ID, d.Revision, contracts.DirectionResume, "", string(partial.ExecutionID))
		if err != nil {
			t.Fatal(err)
		}
		return m.approve(t, r)
	}
	oldReview := resume()
	if _, err := m.target.ExecContext(ctx, `ALTER ROLE `+role+` PASSWORD 'new-disposable-rotation-password'`); err != nil {
		t.Fatal(err)
	}
	oldConfig := cfg.Copy()
	oldConfig.User, oldConfig.Password = roleName, oldPassword
	oldDB := stdlib.OpenDB(*oldConfig)
	err = oldDB.PingContext(ctx)
	_ = oldDB.Close()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatalf("old PostgreSQL password still authenticates; use password-authenticated test TCP connections: %v", err)
	}
	m.input.Password = &newPassword
	if _, err := m.manager.Update(ctx, m.users[0], m.databaseID, m.input); err != nil {
		t.Fatal(err)
	}
	if err := m.manager.TestConnection(ctx, m.users[0], m.databaseID); err != nil {
		t.Fatal("replacement PostgreSQL password did not connect", err)
	}
	if _, err := m.service.Plan(ctx, m.users[0], oldReview.ID, m.evidence, "stale-password-review"); !errors.Is(err, contracts.ErrStaleApproval) {
		t.Fatalf("old connection approval reused after rotation: %v", err)
	}
	head, err := m.evidence.ActiveHead(ctx, m.databaseID)
	if err != nil || head.UnresolvedExecutionID != partial.ExecutionID || head.UnresolvedReason != contracts.GateReasonPartial || m.values(t) != "1,1,0,0" {
		t.Fatalf("rotation altered origin/checkpoint: %+v %v", head, err)
	}
	fresh := resume()
	if fresh.Round <= oldReview.Round || fresh.ConnectionRevision <= oldReview.ConnectionRevision || fresh.Checksum == oldReview.Checksum {
		t.Fatal("fresh recovery did not bind the new connection snapshot")
	}
	result := m.run(t, m.enqueue(t, fresh), nil, false)
	head, err = m.evidence.ActiveHead(ctx, m.databaseID)
	if err != nil || result.Status != contracts.JobStatusSuccess || result.CommittedBatches != 2 || result.CommittedRows != 4 || head.ExecutionID != partial.ExecutionID || head.UnresolvedReason != "" || m.values(t) != "1,1,1,1" {
		t.Fatalf("rotated recovery repeated or lost batches: %+v %+v %v", result, head, err)
	}
}
