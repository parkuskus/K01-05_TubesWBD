package legacy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	m1 "if3110.local/db-platform/internal/migration"
)

func TestPostgresLegacyImportIsDryRunByDefaultAndIdempotent(t *testing.T) {
	platformDSN := strings.TrimSpace(os.Getenv("PLATFORM_TEST_DATABASE_URL"))
	targetDSN := strings.TrimSpace(os.Getenv("TARGET_TEST_DATABASE_URL"))
	if platformDSN == "" || targetDSN == "" {
		t.Skip("set dedicated PLATFORM_TEST_DATABASE_URL and TARGET_TEST_DATABASE_URL")
	}
	if !dedicatedTestURL(platformDSN) || !dedicatedTestURL(targetDSN) {
		t.Fatal("legacy import integration requires dedicated platform_test/target_test databases")
	}
	ctx := context.Background()
	platformDB := openIsolatedDatabase(t, platformDSN, "legacy_import_platform")
	targetDB := openIsolatedDatabase(t, targetDSN, "legacy_import_target")
	var legacySchemaExists bool
	if err := targetDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='if3110_platform')`).Scan(&legacySchemaExists); err != nil {
		t.Fatal(err)
	}
	if legacySchemaExists {
		if dedicatedTestURL(targetDSN) {
			if _, err := targetDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
				t.Fatalf("cannot reset test-owned target metadata schema: %v", err)
			}
		} else {
			t.Skip("target test database already has if3110_platform; refusing to modify existing target history")
		}
	}
	targetSchemaCreated := false
	t.Cleanup(func() {
		if targetSchemaCreated {
			if _, err := targetDB.ExecContext(context.Background(), `DROP SCHEMA if3110_platform CASCADE`); err != nil {
				t.Error("cannot clean test-owned target metadata schema")
			}
		}
	})
	if err := migrations.Apply(ctx, platformDB); err != nil {
		t.Fatal(err)
	}
	var actorID, databaseID int64
	if err := platformDB.QueryRowContext(ctx, `INSERT INTO users(username,password_hash,is_platform_admin) VALUES('legacy-import-admin','test',true) RETURNING id`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if err := platformDB.QueryRowContext(ctx, `INSERT INTO database_connections(name,host,port,database_name,username,ssl_mode,password_ciphertext) VALUES('legacy-import-target','localhost',5432,'target','test','disable',$1) RETURNING id`, make([]byte, 29)).Scan(&databaseID); err != nil {
		t.Fatal(err)
	}
	targetSchemaCreated = true
	if err := m1.EnsureSchema(ctx, targetDB); err != nil {
		t.Fatal(err)
	}
	executed := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		version int
		title   string
		sql     string
		status  string
		error   string
		at      any
	}{
		{1, "legacy one", "CREATE TABLE legacy_sql_must_not_run(id int)", "APPLIED", "", executed},
		{2, "legacy two", "ALTER TABLE items ADD COLUMN old int", "APPLIED", "", executed.Add(time.Minute)},
		{3, "legacy draft", "ALTER TABLE items ADD COLUMN draft int", "DRAFT", "", nil},
		{4, "legacy failed", "ALTER TABLE missing ADD COLUMN failed int", "FAILED", "legacy diagnostic", executed.Add(2 * time.Minute)},
	} {
		if _, err := targetDB.ExecContext(ctx, `INSERT INTO if3110_platform.migration_history(version,title,sql_text,status,created_by,executed_by,error_message,executed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, row.version, row.title, row.sql, row.status, fmt.Sprint(actorID), fmt.Sprint(actorID), row.error, row.at); err != nil {
			t.Fatal(err)
		}
	}

	importer, err := NewImporter(platformDB)
	if err != nil {
		t.Fatal(err)
	}
	databaseIDText := fmt.Sprint(databaseID)
	actorIDText := fmt.Sprint(actorID)
	preview, err := importer.Preview(ctx, databaseIDText, targetDB)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Total != 4 || preview.Applied != 2 || preview.Drafts != 1 || preview.Failed != 1 {
		t.Fatalf("Preview() = %+v, want 4 rows split 2/1/1", preview)
	}
	var mappingCount int
	var definitionCount int
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM legacy_migration_map`).Scan(&mappingCount); err != nil || mappingCount != 0 {
		t.Fatalf("dry run wrote %d mapping rows: %v", mappingCount, err)
	}
	if _, err := targetDB.ExecContext(ctx, `CREATE TABLE if3110_platform.migration_history_v2(id BIGINT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.Apply(ctx, databaseIDText, targetDB, actorIDText); !errors.Is(err, ErrImportConflict) {
		t.Fatalf("Apply() with partial M2 schema error=%v, want conflict", err)
	}
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM migration_definitions WHERE database_id=$1`, databaseID).Scan(&definitionCount); err != nil || definitionCount != 0 {
		t.Fatalf("partial M2 preflight left %d platform definitions: %v", definitionCount, err)
	}
	if _, err := targetDB.ExecContext(ctx, `DROP TABLE if3110_platform.migration_history_v2`); err != nil {
		t.Fatal(err)
	}

	first, err := importer.Apply(ctx, databaseIDText, targetDB, actorIDText)
	if err != nil {
		t.Fatal(err)
	}
	var historyCount, mapCount int
	var activeVersion int64
	var activeMigrationID, activeExecutionID string
	if err := targetDB.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.migration_history_v2`).Scan(&historyCount); err != nil {
		t.Fatal(err)
	}
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM legacy_migration_map`).Scan(&mapCount); err != nil {
		t.Fatal(err)
	}
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM migration_definitions WHERE database_id=$1`, databaseID).Scan(&definitionCount); err != nil {
		t.Fatal(err)
	}
	if err := targetDB.QueryRowContext(ctx, `SELECT active_head_version,active_head_migration_id,active_head_execution_id FROM if3110_platform.database_migration_state WHERE singleton_id=1`).Scan(&activeVersion, &activeMigrationID, &activeExecutionID); err != nil {
		t.Fatal(err)
	}
	if historyCount != 2 || mapCount != 4 || definitionCount != 4 || activeVersion != 2 || activeMigrationID == "" || activeExecutionID == "" {
		t.Fatalf("imported state history=%d map=%d definitions=%d head=(%d,%q,%q)", historyCount, mapCount, definitionCount, activeVersion, activeMigrationID, activeExecutionID)
	}
	var legacyRows int
	if err := targetDB.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.migration_history`).Scan(&legacyRows); err != nil || legacyRows != 4 {
		t.Fatalf("legacy evidence rows=%d, err=%v; want preserved rows", legacyRows, err)
	}
	var accidentalTable sql.NullString
	if err := targetDB.QueryRowContext(ctx, `SELECT to_regclass('legacy_sql_must_not_run')::text`).Scan(&accidentalTable); err != nil || accidentalTable.Valid {
		t.Fatalf("legacy SQL was executed: table=%v err=%v", accidentalTable, err)
	}
	var failedStatus, failedError, createdBy, executedBy string
	var failedAt time.Time
	if err := platformDB.QueryRowContext(ctx, `SELECT legacy_status,legacy_error_message,legacy_created_by,legacy_executed_by,legacy_executed_at FROM legacy_migration_map WHERE database_id=$1 AND legacy_version=4`, databaseID).Scan(&failedStatus, &failedError, &createdBy, &executedBy, &failedAt); err != nil {
		t.Fatal(err)
	}
	if failedStatus != "FAILED" || failedError != "legacy diagnostic" || createdBy != actorIDText || executedBy != actorIDText || !failedAt.Equal(executed.Add(2*time.Minute)) {
		t.Fatal("import lost failed source provenance")
	}
	var unresolvedDrafts, inventedAttempts int
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM migration_definitions WHERE database_id=$1 AND version IN (3,4) AND state='DRAFT' AND attempted_at IS NULL`, databaseID).Scan(&unresolvedDrafts); err != nil || unresolvedDrafts != 2 {
		t.Fatalf("unresolved M1 rows must remain reviewable drafts: count=%d err=%v", unresolvedDrafts, err)
	}
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM migration_attempt_history`).Scan(&inventedAttempts); err != nil || inventedAttempts != 0 {
		t.Fatalf("import fabricated %d attempt records: %v", inventedAttempts, err)
	}
	snapshot := func(db *sql.DB, table, order string) string {
		t.Helper()
		var raw string
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY "+order+"),'[]'::jsonb)::text FROM "+table+" r").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// Compare full immutable/source rows, not just counts or new report totals.
	targetSnapshots := map[string]string{}
	for _, table := range []string{"migration_history", "migration_history_v2", "execution_commits"} {
		targetSnapshots[table] = snapshot(targetDB, "if3110_platform."+table, "to_jsonb(r)::text")
	}
	mappingSnapshot := snapshot(platformDB, "legacy_migration_map", "legacy_row_id")
	ledgerSnapshot := snapshot(platformDB, "schema_migrations", "version")
	second, err := importer.Apply(ctx, databaseIDText, targetDB, actorIDText)
	if err != nil {
		t.Fatal(err)
	}
	if first.Imported != 4 || second.Imported != 4 {
		t.Fatalf("Apply() reports = first %+v second %+v; want all four mapped", first, second)
	}
	if err := targetDB.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.migration_history_v2`).Scan(&historyCount); err != nil || historyCount != 2 {
		t.Fatalf("repeat import changed history count to %d: %v", historyCount, err)
	}
	if _, err := importer.Preview(ctx, databaseIDText, targetDB); err != nil {
		t.Fatal(err)
	}
	for table, before := range targetSnapshots {
		if after := snapshot(targetDB, "if3110_platform."+table, "to_jsonb(r)::text"); after != before {
			t.Fatalf("repeat import/preview changed %s", table)
		}
	}
	if snapshot(platformDB, "legacy_migration_map", "legacy_row_id") != mappingSnapshot || snapshot(platformDB, "schema_migrations", "version") != ledgerSnapshot {
		t.Fatal("repeat import changed provenance or applied migration ledger")
	}
	if _, err := targetDB.ExecContext(ctx, `UPDATE if3110_platform.migration_history SET error_message='changed after import' WHERE version=4`); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.Apply(ctx, databaseIDText, targetDB, actorIDText); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("Apply() after source drift error=%v, want ErrSourceChanged", err)
	}
	if snapshot(platformDB, "legacy_migration_map", "legacy_row_id") != mappingSnapshot {
		t.Fatal("rejected import overwrote original provenance")
	}
}

func dedicatedTestURL(dsn string) bool {
	u, err := url.Parse(dsn)
	return err == nil && (u.Path == "/platform_test" || u.Path == "/target_test" || u.Path == "/target_test_a" || u.Path == "/target_test_b")
}

func openIsolatedDatabase(t *testing.T, dsn, prefix string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.ExecContext(context.Background(), "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal("cannot create isolated legacy import schema")
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Error("cannot clean isolated legacy import schema")
		}
	})
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
