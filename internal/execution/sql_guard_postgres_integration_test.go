package execution

import (
	"context"
	"fmt"
	"testing"
	"time"

	"if3110.local/db-platform/internal/contracts"
)

// A rejected proof write must never leave user data committed. These inputs
// used to escape the transaction through aliases or incorrectly masked SQL.
func TestPostgresSQLGuardPreservesAtomicity(t *testing.T) {
	_, targetDSN := getTestDatabaseDSNs(t)
	db := openRealTargetTestDB(t, targetDSN)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE;
		CREATE SCHEMA sql_guard_fixture;
		CREATE TABLE sql_guard_fixture.items (id int PRIMARY KEY, value int NOT NULL);
		INSERT INTO sql_guard_fixture.items VALUES (1,0)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE; DROP SCHEMA sql_guard_fixture CASCADE`)
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := EnsureTargetSchemaV2(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE FUNCTION sql_guard_fixture.reject_proof() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'fixture proof write rejected' USING ERRCODE='23514'; END $$;
		CREATE TRIGGER reject_proof BEFORE INSERT ON if3110_platform.execution_commits
		FOR EACH ROW EXECUTE FUNCTION sql_guard_fixture.reject_proof()`); err != nil {
		t.Fatal(err)
	}
	for i, query := range []string{
		`ABORT; UPDATE sql_guard_fixture.items SET value=value+1;`,
		`UPDATE sql_guard_fixture.items SET value=value+1; SELECT E'\''; COMMIT; SELECT 'ok';`,
		`UPDATE sql_guard_fixture.items SET value=value+1; /* outer /* inner */ SELECT */ COMMIT;`,
		`UPDATE sql_guard_fixture.items SET value=value+1; SELECT $$'$$; COMMIT; SELECT $$'$$;`,
		`UPDATE sql_guard_fixture.items SET value=value+1; SELECT E'it\'s valid'; SELECT $$COMMIT; 'text'$$;`,
	} {
		t.Run(fmt.Sprintf("boundary_%d", i), func(t *testing.T) {
			if _, err := conn.ExecContext(ctx, `UPDATE sql_guard_fixture.items SET value=0`); err != nil {
				t.Fatal(err)
			}
			plan := contracts.ExecutionPlan{
				RequestID: "guard-request", ExecutionID: contracts.ExecutionID(fmt.Sprintf("guard-%d", i)),
				MigrationID: "guard-migration", RevisionID: "guard-revision", Version: 1,
				Direction: contracts.DirectionApply, Mode: contracts.ModeNormal, ActorID: "guard-actor",
				TargetDatabaseID: "guard-db", TargetConnectionRevision: 1, PolicyVersion: 1,
				UpSQL: query, DownSQL: "SELECT 1;",
			}
			result, err := NewOrdinaryExecutor().Execute(ctx, buildExecutionEnv(conn, plan, "guard-job", "guard-attempt"))
			if err != nil {
				t.Fatal(err)
			}
			var value, proofs, history int
			if err := conn.QueryRowContext(ctx, `SELECT value FROM sql_guard_fixture.items WHERE id=1`).Scan(&value); err != nil {
				t.Fatal(err)
			}
			if err := conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM if3110_platform.execution_commits),
				(SELECT count(*) FROM if3110_platform.migration_history_v2)`).Scan(&proofs, &history); err != nil {
				t.Fatal(err)
			}
			head, err := ReadActiveHead(ctx, conn)
			if err != nil {
				t.Fatal(err)
			}
			if value != 0 || proofs != 0 || history != 0 || head.ExecutionID != "" {
				t.Fatalf("atomicity violated: value=%d proofs=%d history=%d head=%s result=%s/%s", value, proofs, history, head.ExecutionID, result.JobStatus, result.ErrorCode)
			}
			wantCode := "FORBIDDEN_TX_CONTROL"
			if i == 4 {
				wantCode = "23514" // Valid SQL reaches the deliberately rejected proof write and rolls back.
			}
			if result.ErrorCode != wantCode {
				t.Fatalf("boundary was not rejected before SQL: %+v", result)
			}
		})
	}
}
