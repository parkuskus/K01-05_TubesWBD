package execution

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"
	"time"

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
}
