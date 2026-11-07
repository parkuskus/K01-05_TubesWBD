package execution

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/internal/contracts"
)

type evidencePageDriver struct{ query *string }
type evidencePageConn struct{ state *evidencePageDriver }
type evidencePageRows struct{}

func (d evidencePageDriver) Open(string) (driver.Conn, error) {
	return evidencePageConn{state: &d}, nil
}
func (c evidencePageConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c evidencePageConn) Close() error                        { return nil }
func (c evidencePageConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c evidencePageConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*c.state.query = query
	return evidencePageRows{}, nil
}
func (evidencePageRows) Columns() []string {
	return []string{"id", "execution_id", "job_id", "request_id", "migration_id", "revision_id", "version", "direction", "mode", "executed_sql", "plan_checksum", "actor_id", "head_before", "head_after", "reverts_execution_id", "committed_at"}
}
func (evidencePageRows) Close() error              { return nil }
func (evidencePageRows) Next([]driver.Value) error { return io.EOF }

type evidencePageProvider struct{ db *sql.DB }

func (p evidencePageProvider) Pool(context.Context, contracts.DatabaseID) (*sql.DB, error) {
	return p.db, nil
}

func TestCommitHistoryPageFiltersRollbackPairsBeforeLimit(t *testing.T) {
	var capturedQuery string
	name := "evidence-page-test"
	sql.Register(name, evidencePageDriver{query: &capturedQuery})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reader, err := NewTargetCommitEvidenceReader(evidencePageProvider{db: db})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ListCommitHistoryPage(context.Background(), "12", time.Time{}, "", 51, true); err != nil {
		t.Fatal(err)
	}
	query := strings.ToUpper(capturedQuery)
	filter, limit := strings.Index(query, "NOT EXISTS"), strings.Index(query, "LIMIT")
	if filter < 0 || limit < 0 || filter > limit {
		t.Fatalf("rollback pair filter must precede SQL LIMIT: %s", capturedQuery)
	}
	if !strings.Contains(query, "JOIN IF3110_PLATFORM.MIGRATION_HISTORY_V2 ORIGINAL ON ORIGINAL.EXECUTION_ID=ROLLBACK.REVERTS_EXECUTION_ID") || !strings.Contains(query, "ORIGINAL.MIGRATION_ID=ROLLBACK.MIGRATION_ID") {
		t.Fatalf("Hide rollback must require an existing same-migration original: %s", capturedQuery)
	}
}

func TestCommitHistoryPageSQLHidesOnlyExactPairsBeforePaging(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("PLATFORM_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL not set; skipping live PostgreSQL query test")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Path != "/platform_test" {
		t.Fatal("use dedicated platform_test database")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TEMP TABLE history_page_probe (id bigint primary key, execution_id text, job_id text, request_id text, migration_id text, revision_id text, version bigint, direction text, mode text, executed_sql text, plan_checksum text, actor_id text, head_before text, head_after text, reverts_execution_id text, committed_at timestamptz)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX history_page_probe_timeline_idx ON history_page_probe (committed_at, ('commit:' || id::text))`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	rows := []struct {
		id        int
		exec      string
		migration string
		direction string
		reverts   string
	}{
		{1, "original", "migration-A", "APPLY", ""},
		{2, "rollback", "migration-A", "ROLLBACK", "original"},
		{3, "orphan-rollback", "migration-A", "ROLLBACK", "missing-original"},
		{4, "other-original", "migration-B", "APPLY", ""},
		{5, "cross-migration-rollback", "migration-A", "ROLLBACK", "other-original"},
	}
	for i, row := range rows {
		if _, err := db.ExecContext(ctx, `INSERT INTO history_page_probe VALUES($1,$2,'job','request',$3,'revision',1,$4,'NORMAL','SELECT 1','checksum','actor','','',$5,$6)`, row.id, row.exec, row.migration, row.direction, row.reverts, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `SET enable_seqscan=off`); err != nil {
		t.Fatal(err)
	}
	planRows, err := db.QueryContext(ctx, `EXPLAIN SELECT id FROM history_page_probe WHERE (committed_at,'commit:' || id::text) > ($1::timestamptz,$2::text) ORDER BY committed_at,'commit:' || id::text LIMIT $3`, base, "commit:1", 2)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for planRows.Next() {
		var line string
		if err := planRows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
	}
	if err := planRows.Err(); err != nil {
		t.Fatal(err)
	}
	planRows.Close()
	if _, err := db.ExecContext(ctx, `RESET enable_seqscan`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "history_page_probe_timeline_idx") {
		t.Fatalf("target timeline EXPLAIN did not use keyset index: %s", plan.String())
	}
	query := strings.ReplaceAll(commitHistoryPageSQL, "if3110_platform.migration_history_v2", "history_page_probe")
	var got []string
	var cursorTime any
	cursorID := ""
	for pageNo := 0; pageNo < 3; pageNo++ {
		result, err := db.QueryContext(ctx, query, cursorTime, cursorID, true, 2)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for result.Next() {
			var event contracts.CommitHistoryEvent
			var exec, job, request, migration, revision, direction, mode, actor, headBefore, headAfter, reverts string
			if err := result.Scan(&event.ID, &exec, &job, &request, &migration, &revision, &event.Version, &direction, &mode, &event.ExecutedSQL, &event.PlanChecksum, &actor, &headBefore, &headAfter, &reverts, &event.CommittedAt); err != nil {
				t.Fatal(err)
			}
			got = append(got, exec)
			cursorTime = event.CommittedAt
			cursorID = "commit:" + strconv.FormatInt(event.ID, 10)
			count++
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		result.Close()
		if count < 2 {
			break
		}
	}
	if fmt.Sprint(got) != "[orphan-rollback other-original cross-migration-rollback]" {
		t.Fatalf("visible records with Hide rollback = %v", got)
	}
}
