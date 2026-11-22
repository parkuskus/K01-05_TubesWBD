package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/api"
	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
	m1 "if3110.local/db-platform/internal/migration"
	"if3110.local/db-platform/internal/platform"
)

func TestPostgresImportCLIReportsAndFlushesTelemetry(t *testing.T) {
	platformDSN, targetDSN := os.Getenv("PLATFORM_TEST_DATABASE_URL"), os.Getenv("TARGET_TEST_DATABASE_URL")
	if platformDSN == "" || targetDSN == "" {
		t.Skip("set dedicated PLATFORM_TEST_DATABASE_URL and TARGET_TEST_DATABASE_URL")
	}
	platformURL, err := url.Parse(platformDSN)
	if err != nil || platformURL.Path != "/platform_test" {
		t.Fatal("use dedicated platform_test database")
	}
	targetURL, err := url.Parse(targetDSN)
	if err != nil || (targetURL.Path != "/target_test" && targetURL.Path != "/target_test_a" && targetURL.Path != "/target_test_b") {
		t.Fatal("use dedicated target_test database")
	}
	preserveTelemetry(t)
	t.Chdir(t.TempDir()) // config.Load must never read a developer's .env.
	ctx := context.Background()
	admin, err := sql.Open("pgx", platformDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("import_cli_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	defer admin.ExecContext(ctx, "DROP SCHEMA "+quoted+" CASCADE")
	query := platformURL.Query()
	query.Set("search_path", schema)
	platformURL.RawQuery = query.Encode()
	cfg, err := pgx.ParseConfig(platformURL.String())
	if err != nil {
		t.Fatal("invalid test platform DSN")
	}
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	target, err := sql.Open("pgx", targetDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if _, err := target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
		t.Fatal(err)
	}
	defer target.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`)
	if err := m1.EnsureSchema(ctx, target); err != nil {
		t.Fatal(err)
	}
	// These are stored source texts, deliberately invalid for this target.
	if _, err := target.ExecContext(ctx, `INSERT INTO if3110_platform.migration_history(version,title,sql_text,status,created_by,executed_by,error_message,executed_at) VALUES
	 (1,'old applied','SELECT ''source-sql-secret'' FROM missing_import_table','APPLIED','old-author','old-executor','',now()),
	 (2,'old failure','SELECT ''failed-sql-secret'' FROM missing_import_table','FAILED','old-author','old-executor','old-error-secret',NULL),
	 (3,'old draft','SELECT ''draft-sql-secret''','DRAFT','old-author','','',NULL)`); err != nil {
		t.Fatal(err)
	}
	var actor, nonAdmin contracts.UserID
	for index, id := range []*contracts.UserID{&actor, &nonAdmin} {
		if err := db.QueryRowContext(ctx, `INSERT INTO users(username,password_hash,is_platform_admin) VALUES($1,'hash',$2) RETURNING id::text`, fmt.Sprintf("importer-%d", index), index == 0).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	key := bytes.Repeat([]byte{0xcd}, 32)
	manager, err := database.NewManager(db, platform.NewService(db), key)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	password, present := targetURL.User.Password()
	if !present {
		t.Fatal("target test DSN must have a synthetic password")
	}
	port := 5432
	if targetURL.Port() != "" {
		port, err = strconv.Atoi(targetURL.Port())
		if err != nil {
			t.Fatal(err)
		}
	}
	connection, err := manager.Create(ctx, actor, database.ConnectionInput{
		Name: "import-cli-target", Host: targetURL.Hostname(), Port: port, Database: strings.TrimPrefix(targetURL.Path, "/"),
		Username: targetURL.User.Username(), Password: &password, SSLMode: targetURL.Query().Get("sslmode"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_ENV", "test")
	t.Setenv("PLATFORM_DATABASE_URL", platformURL.String())
	t.Setenv("CSRF_AUTH_KEY", strings.Repeat("ab", 32))
	t.Setenv("DATABASE_CREDENTIAL_KEY", hex.EncodeToString(key))

	invoke := func(t *testing.T, args []string, writer io.Writer, wantStatus, mode string) {
		t.Helper()
		var diagnostics diagnosticBuffer
		err := run(args, writer, &diagnostics)
		if (err != nil) != (wantStatus == "FAILED") {
			t.Fatalf("run() error=%v, want %s", err, wantStatus)
		}
		assertImportTelemetry(t, diagnostics.Bytes(), wantStatus, mode)
		for _, secret := range []string{password, "source-sql-secret", "failed-sql-secret", "draft-sql-secret", "old-error-secret", hex.EncodeToString(key), strings.Repeat("ab", 32)} {
			if strings.Contains(diagnostics.String(), secret) {
				t.Fatal("import diagnostics leaked fixture data or credentials")
			}
		}
	}
	args := []string{"--database-id", string(connection.ID)}
	t.Run("dry run", func(t *testing.T) {
		var out bytes.Buffer
		invoke(t, args, &out, "SUCCESS", "DRY-RUN")
		if out.String() != fmt.Sprintf("DRY-RUN database=%s total=3 applied=1 drafts=1 failed=1 imported=0 fresh=false\n", connection.ID) {
			t.Fatalf("report=%q", out.String())
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM legacy_migration_map`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("dry run wrote mappings=%d: %v", count, err)
		}
	})
	t.Run("non admin", func(t *testing.T) {
		var out bytes.Buffer
		invoke(t, append(args, "--actor-id", string(nonAdmin), "--apply"), &out, "FAILED", "APPLY")
	})
	for _, name := range []string{"apply", "idempotent rerun"} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			invoke(t, append(args, "--actor-id", string(actor), "--apply"), &out, "SUCCESS", "APPLY")
			if out.String() != fmt.Sprintf("APPLIED database=%s total=3 applied=1 drafts=1 failed=1 imported=3 fresh=false\n", connection.ID) {
				t.Fatalf("report=%q", out.String())
			}
			var histories, proofs, attempts int
			if err := target.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM if3110_platform.migration_history_v2),(SELECT count(*) FROM if3110_platform.execution_commits)`).Scan(&histories, &proofs); err != nil || histories != 1 || proofs != 1 {
				t.Fatalf("baseline history=%d proofs=%d: %v", histories, proofs, err)
			}
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM migration_attempt_history`).Scan(&attempts); err != nil || attempts != 0 {
				t.Fatalf("import invented %d attempts: %v", attempts, err)
			}
		})
	}
	t.Run("history provenance", func(t *testing.T) {
		handler, err := api.NewExecutionHandler(jobs.NewPostgresJobStore(db), execution.NewTargetEvidenceReader(manager), platform.NewService(db), importSessions{actor: actor})
		if err != nil {
			t.Fatal(err)
		}
		denied := httptest.NewRecorder()
		handler.ServeHTTP(denied, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/databases/%s/history", connection.ID), nil))
		if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "source-sql-secret") {
			t.Fatal("platform admin without a database grant read imported SQL")
		}
		var group int64
		if err := db.QueryRowContext(ctx, `INSERT INTO groups(name) VALUES('import-readers') RETURNING id`).Scan(&group); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO group_memberships(group_id,user_id) VALUES($1,$2)`, group, actor); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO group_database_access(group_id,database_id,level) VALUES($1,$2,1)`, group, connection.ID); err != nil {
			t.Fatal(err)
		}
		for _, hide := range []bool{false, true} {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/databases/%s/history?limit=1&hide_rollback=%t", connection.ID, hide), nil))
			var raw struct {
				Data struct {
					Events []map[string]any `json:"events"`
					Next   *string          `json:"next_cursor"`
				} `json:"data"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &raw) != nil || len(raw.Data.Events) != 1 || raw.Data.Next != nil {
				t.Fatalf("history=%d %s", response.Code, response.Body.String())
			}
			event := raw.Data.Events[0]
			if event["sql_capture"] != "LEGACY_UNVERIFIED" || event["executed_sql"] != "" || event["legacy_sql"] != "SELECT 'source-sql-secret' FROM missing_import_table" || event["status"] != "SUCCESS" || event["record_kind"] != "COMMIT" || event["attempt_id"] != nil || event["actor_id"] != "old-executor" {
				t.Fatalf("imported history invented a dispatch or attempt: %v", event)
			}
		}
	})
	t.Run("report failure", func(t *testing.T) {
		invoke(t, args, failedReportWriter{}, "FAILED", "DRY-RUN")
	})
	t.Run("changed source", func(t *testing.T) {
		if _, err := target.ExecContext(ctx, `UPDATE if3110_platform.migration_history SET error_message='source changed' WHERE version=2`); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		invoke(t, append(args, "--actor-id", string(actor), "--apply"), &out, "FAILED", "APPLY")
	})
}

type failedReportWriter struct{}

func (failedReportWriter) Write([]byte) (int, error) {
	return 0, errors.New("synthetic output failure")
}

// The history projection uses real authorization/storage/evidence; authentication
// is supplied directly here because this test exercises the offline CLI, not login.
type importSessions struct{ actor contracts.UserID }

func (importSessions) Create(http.ResponseWriter, *http.Request, auth.LoginProof) error { return nil }
func (importSessions) Logout(http.ResponseWriter, *http.Request) error                  { return nil }
func (s importSessions) RequireSessionWithError(next http.Handler, _ func(http.ResponseWriter, *http.Request, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), s.actor)))
	})
}
