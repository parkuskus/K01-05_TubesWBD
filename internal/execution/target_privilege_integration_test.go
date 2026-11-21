package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"if3110.local/db-platform/internal/contracts"
)

// The suite administrator creates disposable roles. All executor statements
// below run as a role without SUPERUSER/CREATEDB/CREATEROLE/BYPASSRLS.
func TestPostgresTargetPrivilegeBoundary(t *testing.T) {
	platformDSN, dsn := getTestDatabaseDSNs(t)
	platformDB, platformSchema := openIsolatedPlatformTestDB(t, platformDSN, "privilege_platform")
	db := openRealTargetTestDB(t, dsn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "privilege_" + hex.EncodeToString(suffix[:])
	role := pgx.Identifier{name + "_executor"}.Sanitize()
	reader := pgx.Identifier{name + "_reader"}.Sanitize()
	writer := pgx.Identifier{name + "_writer"}.Sanitize()
	schema := pgx.Identifier{name}.Sanitize()
	table := pgx.Identifier{name, "items"}.Sanitize()
	var database, admin string
	if err := db.QueryRowContext(ctx, `SELECT current_database(),current_user`).Scan(&database, &admin); err != nil {
		t.Fatal(err)
	}
	if database != "target_test" && database != "target_test_a" {
		t.Fatal("use a disposable target_test database")
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
	for _, r := range []string{role, reader, writer} {
		exec(`CREATE ROLE ` + r + ` NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`)
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), `DROP OWNED BY `+r+` CASCADE; DROP ROLE `+r); err != nil {
				t.Error(err)
			}
		})
		exec(`GRANT ` + r + ` TO ` + pgx.Identifier{admin}.Sanitize())
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS if3110_platform CASCADE; DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	exec(`GRANT CREATE ON DATABASE ` + pgx.Identifier{database}.Sanitize() + ` TO ` + role)
	exec(`CREATE SCHEMA ` + schema + ` AUTHORIZATION ` + role)
	connect := func(r string) *sql.Conn {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `SET ROLE `+r); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = conn.ExecContext(context.Background(), `RESET ROLE`); _ = conn.Close() })
		return conn
	}
	owner := connect(role)
	var super, createDB, createRole, bypass bool
	if err := owner.QueryRowContext(ctx, `SELECT rolsuper,rolcreatedb,rolcreaterole,rolbypassrls FROM pg_roles WHERE rolname=current_user`).Scan(&super, &createDB, &createRole, &bypass); err != nil || super || createDB || createRole || bypass {
		t.Fatal("executor has unnecessary role attributes", err)
	}
	if _, err := owner.ExecContext(ctx, `CREATE TABLE `+table+`(id bigint PRIMARY KEY,value int NOT NULL); INSERT INTO `+table+` VALUES(1,0),(2,0),(3,0)`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureTargetSchemaV2(ctx, owner); err != nil {
		t.Fatal(err)
	}
	exec(`GRANT USAGE ON SCHEMA ` + schema + ` TO ` + reader + `,` + writer + `; GRANT SELECT ON ` + table + ` TO ` + reader + `,` + writer + `; GRANT UPDATE ON ` + table + ` TO ` + writer)
	readConn, writeConn := connect(reader), connect(writer)
	denied := func(conn *sql.Conn, query string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, query)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("expected privilege rejection for %s: %v", query, err)
		}
	}
	var readable int
	if err := readConn.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&readable); err != nil || readable != 3 {
		t.Fatal("read-only role cannot read granted business data", err)
	}
	denied(readConn, `UPDATE `+table+` SET value=99`)
	metadataSQL := []string{
		`DELETE FROM if3110_platform.execution_commits`,
		`UPDATE if3110_platform.database_migration_state SET active_head_version=99`,
		`ALTER TABLE if3110_platform.migration_history_v2 ADD COLUMN tampered int`,
		`DROP SCHEMA if3110_platform CASCADE`,
	}
	for _, query := range metadataSQL {
		denied(writeConn, query)
	}
	platformConn, err := platformDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = platformConn.ExecContext(context.Background(), `RESET ROLE`); _ = platformConn.Close() })
	if _, err := platformConn.ExecContext(ctx, `SET ROLE `+role); err != nil {
		t.Fatal(err)
	}
	denied(platformConn, `SELECT password_ciphertext FROM `+pgx.Identifier{platformSchema, "database_connections"}.Sanitize())
	// Literal bodies are outside the lexical guard's scope. PostgreSQL, not
	// the lexer, denies this dynamic statement for the untrusted writer role.
	dynamic := `DO $body$ BEGIN EXECUTE 'DELETE FROM if3110_platform.execution_commits'; END $body$;`
	if err := ValidateUserSQL(dynamic); err != nil {
		t.Fatal(err)
	}
	denied(writeConn, dynamic)
	denied(owner, `CREATE ROLE cannot_create_cluster_roles`)
	denied(owner, `CREATE DATABASE cannot_create_cluster_databases`)

	plan := contracts.ExecutionPlan{RequestID: "privilege-request", ExecutionID: "privilege-execution", MigrationID: "privilege-migration", RevisionID: "privilege-revision", Version: 1, Direction: contracts.DirectionApply, Mode: contracts.ModeNormal, ActorID: "reviewed-author", TargetDatabaseID: "privilege-target", TargetConnectionRevision: 1, PolicyVersion: 1, UpSQL: `UPDATE ` + table + ` SET value=value+1;`, DownSQL: `UPDATE ` + table + ` SET value=value-1;`}
	plan.PlanChecksum = plan.ComputeChecksum()
	for _, query := range metadataSQL {
		forbidden := plan
		forbidden.UpSQL = query
		forbidden.PlanChecksum = forbidden.ComputeChecksum()
		result, err := NewOrdinaryExecutor().Execute(ctx, buildExecutionEnv(owner, forbidden, "guard-job", "guard-attempt"))
		if err != nil || result.ErrorCode != "FORBIDDEN_INTERNAL_SCHEMA" {
			t.Fatalf("direct metadata SQL passed protocol guard: %+v %v", result, err)
		}
	}
	// Losing proof INSERT privilege after bootstrap must roll business SQL back.
	exec(`REVOKE INSERT ON if3110_platform.execution_commits FROM ` + role)
	result, err := NewOrdinaryExecutor().Execute(ctx, buildExecutionEnv(owner, plan, "privilege-job", "privilege-attempt"))
	if err != nil || result.JobStatus != contracts.JobStatusFailed || result.ErrorCode != "42501" {
		t.Fatalf("missing proof privilege: %+v %v", result, err)
	}
	var changed, proofs, history int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+table+` WHERE value<>0),(SELECT count(*) FROM if3110_platform.execution_commits),(SELECT count(*) FROM if3110_platform.migration_history_v2)`).Scan(&changed, &proofs, &history); err != nil || changed != 0 || proofs != 0 || history != 0 {
		t.Fatal("privilege error left data or evidence committed", err)
	}
	head, err := ReadActiveHead(ctx, owner)
	if err != nil || head.ExecutionID != "" {
		t.Fatalf("privilege failure advanced head: %+v %v", head, err)
	}
	exec(`GRANT INSERT ON if3110_platform.execution_commits TO ` + role)
	plan.ExecutionID = "privilege-normal"
	plan.UpSQL = `ALTER TABLE ` + table + ` ADD COLUMN label text; UPDATE ` + table + ` SET value=value+1;`
	plan.DownSQL = `ALTER TABLE ` + table + ` DROP COLUMN label; UPDATE ` + table + ` SET value=value-1;`
	plan.PlanChecksum = plan.ComputeChecksum()
	result, err = NewOrdinaryExecutor().Execute(ctx, buildExecutionEnv(owner, plan, "normal-job", "normal-attempt"))
	if err != nil || result.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("least-privilege ordinary execution: %+v %v", result, err)
	}
	batch := sampleBatchPlan(contracts.DirectionApply)
	batch.ExecutionID, batch.MigrationID, batch.Version, batch.ExpectedActiveHead = "privilege-batch", "privilege-batch-migration", 2, plan.ExecutionID
	batch.UpSQL, batch.DownSQL = `UPDATE `+table+` SET value=value+1;`, `UPDATE `+table+` SET value=value-1;`
	batch.Batch = contracts.BatchConfig{TableSchema: name, TableName: "items", PrimaryKeyColumn: "id", BatchSize: 2}
	batch.PlanChecksum = batch.ComputeChecksum()
	batchExecutor := NewBatchExecutor(nil, nil)
	result, err = batchExecutor.Execute(ctx, buildExecutionEnv(owner, batch, "batch-job", "batch-attempt"))
	if err != nil || result.JobStatus != contracts.JobStatusSuccess || result.CommittedBatches != 2 || result.CommittedRows != 3 {
		t.Fatalf("least-privilege batch execution: %+v %v", result, err)
	}
	down := batch
	down.Direction, down.ExecutionID, down.OriginExecutionID, down.ExpectedActiveHead = contracts.DirectionRollback, "privilege-batch-down", batch.ExecutionID, batch.ExecutionID
	down.PlanChecksum = down.ComputeChecksum()
	result, err = batchExecutor.Execute(ctx, buildExecutionEnv(owner, down, "batch-down-job", "batch-down-attempt"))
	if err != nil || result.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("least-privilege compensation: %+v %v", result, err)
	}
	down = plan
	down.Direction, down.ExecutionID, down.OriginExecutionID, down.ExpectedActiveHead = contracts.DirectionRollback, "privilege-normal-down", plan.ExecutionID, plan.ExecutionID
	down.PlanChecksum = down.ComputeChecksum()
	result, err = NewOrdinaryExecutor().Execute(ctx, buildExecutionEnv(owner, down, "normal-down-job", "normal-down-attempt"))
	if err != nil || result.JobStatus != contracts.JobStatusSuccess {
		t.Fatalf("least-privilege rollback: %+v %v", result, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+table+` WHERE value<>0),(SELECT count(*) FROM if3110_platform.migration_history_v2)`).Scan(&changed, &history); err != nil || changed != 0 || history != 4 {
		t.Fatalf("role matrix final data/history: changed=%d history=%d %v", changed, history, err)
	}
	head, err = ReadActiveHead(ctx, owner)
	if err != nil || head.ExecutionID != "" || head.UnresolvedReason != "" {
		t.Fatalf("role matrix final head/gate: %+v %v", head, err)
	}
}
