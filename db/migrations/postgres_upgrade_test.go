package migrations

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestPostgresUpgradeRetainsExistingPlatformData(t *testing.T) {
	dsn := os.Getenv("PLATFORM_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PLATFORM_TEST_DATABASE_URL for dedicated PostgreSQL upgrade test")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Path != "/platform_test" {
		t.Fatal("PLATFORM_TEST_DATABASE_URL must point to dedicated platform_test")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	adminDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = adminDB.Close() })
	for _, previous := range []string{"0007", "0012", "0014", "0019", "0020"} {
		t.Run(previous, func(t *testing.T) {
			var suffix [8]byte
			if _, err := rand.Read(suffix[:]); err != nil {
				t.Fatal(err)
			}
			schema := "upgrade_" + hex.EncodeToString(suffix[:])
			if _, err := adminDB.ExecContext(context.Background(), `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
				t.Fatal("cannot create upgrade test schema")
			}
			t.Cleanup(func() {
				if _, err := adminDB.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`); err != nil {
					t.Error("cannot clean upgrade test schema")
				}
			})
			cfg := config.Copy()
			if cfg.RuntimeParams == nil {
				cfg.RuntimeParams = make(map[string]string)
			}
			cfg.RuntimeParams["search_path"] = schema
			db := stdlib.OpenDB(*cfg)
			t.Cleanup(func() { _ = db.Close() })
			prior := fstest.MapFS{}
			filesList, err := fs.Glob(files, "*.sql")
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range filesList {
				if name[:4] > previous {
					continue
				}
				raw, err := fs.ReadFile(files, name)
				if err != nil {
					t.Fatal(err)
				}
				prior[name] = &fstest.MapFile{Data: raw}
			}
			ctx := context.Background()
			if err := applyWithFS(ctx, db, prior); err != nil {
				t.Fatalf("old schema setup failed: %v", err)
			}
			var userID, groupID, databaseID int64
			if err := db.QueryRowContext(ctx, `INSERT INTO users (username,password_hash) VALUES ('old-user','test-hash') RETURNING id`).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `INSERT INTO groups (name) VALUES ('old-group') RETURNING id`).Scan(&groupID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO group_memberships(group_id,user_id) VALUES ($1,$2)`, groupID, userID); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `INSERT INTO database_connections(name,host,port,database_name,username,ssl_mode,password_ciphertext) VALUES ('old-target','localhost',5432,'target','tester','disable',$1) RETURNING id`, make([]byte, 29)).Scan(&databaseID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO group_database_access(group_id,database_id,level) VALUES ($1,$2,2)`, groupID, databaseID); err != nil {
				t.Fatal(err)
			}
			beforePolicy := int64(1)
			if previous >= "0014" {
				if err := db.QueryRowContext(ctx, `SELECT version FROM platform_policy_version WHERE id=true`).Scan(&beforePolicy); err != nil {
					t.Fatal(err)
				}
			}
			if previous == "0020" {
				if _, err := db.ExecContext(ctx, `INSERT INTO jobs(id,request_id,execution_id,database_id,direction,mode,status,actor_id,idempotency_key,idempotency_hash,plan_payload)
				 VALUES('legacy-job','legacy-request','legacy-execution',$1,'APPLY','NORMAL','FAILED',$2,'legacy-key',repeat('a',64),'{"MigrationID":"1","RevisionID":"1:1","Version":1}');`, fmt.Sprint(databaseID), fmt.Sprint(userID)); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO job_attempts(id,job_id,execution_id,attempt_no,worker_id,status,executed_sql,finished_at)
				 VALUES('legacy-attempt','legacy-job','legacy-execution',1,'old-worker','FAILED','SELECT ''possibly only planned'';',now()),
				 ('legacy-committed','legacy-job','legacy-execution',2,'old-worker','COMMITTED','SELECT ''no per-attempt proof'';',now())`); err != nil {
					t.Fatal(err)
				}
			}
			if previous >= "0019" {
				// Existing importer records must survive the all-attempt audit
				// upgrade without being converted into fictional M2 attempts.
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for index, status := range []string{"APPLIED", "DRAFT", "FAILED"} {
					var migrationID int64
					if err := tx.QueryRowContext(ctx, `INSERT INTO migration_definitions(database_id,connection_revision,version,title,state,created_by) VALUES($1,1,$2,'old imported definition','DRAFT',$3) RETURNING id`, databaseID, index+1, userID).Scan(&migrationID); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO migration_revisions(migration_id,revision,up_sql,down_sql,irreversible,reason,mode,batch_plan,notes,checksum) VALUES($1,1,'SELECT 1','',true,'Imported M1 baseline','NORMAL','{}','original notes',repeat('c',64))`, migrationID); err != nil {
						t.Fatal(err)
					}
					if status == "APPLIED" {
						if _, err := tx.ExecContext(ctx, `UPDATE migration_definitions SET state='LOCKED',attempted_at=now() WHERE id=$1`, migrationID); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO legacy_migration_map(database_id,legacy_row_id,legacy_version,legacy_status,source_checksum,migration_id,legacy_execution_id,import_state,legacy_created_by,legacy_executed_by,legacy_error_message,imported_at)
					 VALUES($1,$2,$2,$3,repeat('b',64),$4,$5,'IMPORTED','original author','original executor','original diagnostic',now())`, databaseID, index+1, status, migrationID, fmt.Sprintf("imported-%d", index)); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := func(query string, args ...any) string {
				t.Helper()
				var raw string
				if err := db.QueryRowContext(ctx, query, args...).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				return raw
			}
			ledgerQuery := `SELECT jsonb_agg(to_jsonb(m) ORDER BY version)::text FROM schema_migrations m WHERE version<=$1`
			ledgerBefore := snapshot(ledgerQuery, previous)
			mappingQuery := `SELECT COALESCE(jsonb_agg(to_jsonb(m) ORDER BY legacy_row_id),'[]'::jsonb)::text FROM legacy_migration_map m`
			mappingBefore := ""
			if previous >= "0019" {
				mappingBefore = snapshot(mappingQuery)
			}
			if err := Apply(ctx, db); err != nil {
				t.Fatalf("upgrade failed: %v", err)
			}
			if previous == "0020" {
				var sqlText, legacy, capture, outcome string
				if err := db.QueryRowContext(ctx, `SELECT executed_sql,legacy_sql,sql_capture,status FROM migration_attempt_history WHERE attempt_id='legacy-attempt'`).Scan(&sqlText, &legacy, &capture, &outcome); err != nil {
					t.Fatal(err)
				}
				if sqlText != "" || legacy != "SELECT 'possibly only planned';" || capture != "LEGACY_UNVERIFIED" || outcome != "FAILED" {
					t.Fatalf("legacy history invented a snapshot: %q %q %q", sqlText, legacy, capture)
				}
				if err := db.QueryRowContext(ctx, `SELECT status,executed_sql,sql_capture FROM migration_attempt_history WHERE attempt_id='legacy-committed'`).Scan(&outcome, &sqlText, &capture); err != nil || outcome != "UNKNOWN" || sqlText != "" || capture != "LEGACY_UNVERIFIED" {
					t.Fatalf("old COMMITTED row invented an outcome/SQL: %s %q %s: %v", outcome, sqlText, capture, err)
				}
				for _, query := range []string{
					`UPDATE migration_attempt_history SET status='SUCCESS' WHERE attempt_id='legacy-attempt'`,
					`DELETE FROM migration_attempt_history WHERE attempt_id='legacy-committed'`,
				} {
					if _, err := db.ExecContext(ctx, query); err == nil {
						t.Fatal("upgraded legacy attempt audit was mutable")
					}
				}
			}
			if err := VerifyUpToDate(ctx, db); err != nil {
				t.Fatalf("upgraded schema not current: %v", err)
			}
			var definitions sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT to_regclass('migration_definitions')::text`).Scan(&definitions); err != nil || !definitions.Valid {
				t.Fatalf("definitions schema unavailable after upgrade: %v", err)
			}
			if err := Apply(ctx, db); err != nil {
				t.Fatalf("repeat migration failed: %v", err)
			}
			if snapshot(ledgerQuery, previous) != ledgerBefore || previous >= "0019" && snapshot(mappingQuery) != mappingBefore {
				t.Fatal("upgrade/rerun rewrote applied migration ledger or imported provenance")
			}
			var invented int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM migration_attempt_history WHERE execution_id LIKE 'imported-%'`).Scan(&invented); err != nil || invented != 0 {
				t.Fatalf("upgrade invented %d imported attempts: %v", invented, err)
			}
			var leader sql.NullInt64
			var username, groupName string
			var level, version int64
			if err := db.QueryRowContext(ctx, `SELECT username FROM users WHERE id=$1`, userID).Scan(&username); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT name, leader_user_id FROM groups WHERE id=$1`, groupID).Scan(&groupName, &leader); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT level FROM group_database_access WHERE group_id=$1 AND database_id=$2`, groupID, databaseID).Scan(&level); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT version FROM platform_policy_version WHERE id=true`).Scan(&version); err != nil {
				t.Fatal(err)
			}
			if username != "old-user" || groupName != "old-group" || leader.Valid || level != 2 || version != beforePolicy {
				t.Fatalf("upgrade changed old data: user=%q group=%q leader=%v level=%d policy=%d", username, groupName, leader.Valid, level, version)
			}
		})
	}
}
