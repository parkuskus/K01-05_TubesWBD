package execution

import (
	"errors"
	"strings"
	"testing"

	"if3110.local/db-platform/internal/contracts"
)

func TestSQLGuardTransactionBoundaryAliasesAndLiterals(t *testing.T) {
	for name, query := range map[string]string{
		"abort":          "ABORT; UPDATE public.items SET value=1;",
		"abort chain":    "ABORT WORK AND CHAIN;",
		"prepare":        "PREPARE TRANSACTION 'prepared-migration';",
		"escaped quote":  `SELECT E'\''; COMMIT; SELECT 'ok';`,
		"nested comment": `/* outer /* inner */ SELECT */ COMMIT;`,
		"dollar quote":   `SELECT $$'$$; COMMIT; SELECT $$'$$;`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateUserSQL(query); !errors.Is(err, ErrForbiddenManualTxControl) {
				t.Fatalf("transaction boundary accepted: error=%v", err)
			}
		})
	}
	for name, query := range map[string]string{
		"escaped text":   `SELECT E'it\'s COMMIT; text';`,
		"nested comment": `/* outer /* inner */ COMMIT; */ SELECT 1;`,
		"dollar body":    `DO $body$ BEGIN RAISE NOTICE 'COMMIT;'; END $body$;`,
		"quoted name":    `CREATE TABLE "some; name" ("where" text DEFAULT 'x');`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateUserSQL(query); err != nil {
				t.Fatalf("literal/comment rejected: %v", err)
			}
		})
	}
}

func TestSQLGuardRejectsAmbiguousQuoting(t *testing.T) {
	for _, query := range []string{
		`SELECT 'unterminated`, `SELECT $$unterminated`, `SELECT $tag$unterminated`,
		`/* outer /* inner */`, `SELECT "unterminated`, `SELECT 'bare\backslash'`,
		`DROP SCHEMA U&"if3110\005fplatform" CASCADE`,
		`SELECT $tég$'$tég$; COMMIT; SELECT $tég$'$tég$;`,
	} {
		if err := ValidateUserSQL(query); !errors.Is(err, ErrAmbiguousSQL) {
			t.Errorf("ambiguous quoting accepted: %q, error=%v", query, err)
		}
		if err := ValidateScopeWhere(query); !errors.Is(err, ErrForbiddenBatchScope) {
			t.Errorf("ambiguous scope accepted: error=%v", err)
		}
	}
}

func TestSQLGuardBatchLiteralOffsets(t *testing.T) {
	cfg := contracts.BatchConfig{TableSchema: "public", TableName: "items", PrimaryKeyColumn: "id", BatchSize: 2}
	for _, literal := range []string{`E'it\'s WHERE; text'`, `$tag$WHERE; 'text'$tag$`} {
		query := "UPDATE public.items SET label=" + literal + " /* outer /* inner */ WHERE */ WHERE id > 0;"
		up, err := BuildScopedBatchUpdateSQL(query, cfg)
		if err != nil || !strings.Contains(up, literal) || !strings.Contains(up, "WHERE (id > 0) AND") {
			t.Fatalf("up rewrite lost SQL boundaries: %q, %v", up, err)
		}
		down, err := BuildBatchCompensateSQL(query, cfg)
		if err != nil || !strings.Contains(down, literal) || !strings.Contains(down, "WHERE (id > 0) AND") {
			t.Fatalf("down rewrite lost SQL boundaries: %q, %v", down, err)
		}
	}
}
