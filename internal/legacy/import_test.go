package legacy

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestValidateRowsAcceptsContiguousAppliedHistoryAndUnresolvedTail(t *testing.T) {
	now := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	rows := []Row{
		{ID: 1, Version: 1, SQLText: "CREATE TABLE a(id int)", Status: StatusApplied, ExecutedAt: &now},
		{ID: 2, Version: 2, SQLText: "ALTER TABLE a ADD COLUMN x int", Status: StatusApplied, ExecutedAt: &now},
		{ID: 3, Version: 3, SQLText: "SELECT 1", Status: StatusDraft},
		{ID: 4, Version: 4, SQLText: "SELECT 2", Status: StatusFailed, ExecutedAt: &now},
	}
	if err := ValidateRows(rows); err != nil {
		t.Fatalf("ValidateRows() = %v, want valid contiguous APPLIED prefix", err)
	}
}

func TestDedicatedTestURLAcceptsCIProvisionedDatabasesOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		dsn  string
		want bool
	}{
		{"platform test", "postgres://user:pass@localhost/platform_test?sslmode=disable", true},
		{"target test", "postgres://user:pass@localhost/target_test?sslmode=disable", true},
		{"CI target A", "postgres://user:pass@localhost/target_test_a?sslmode=disable", true},
		{"CI target B", "postgres://user:pass@localhost/target_test_b?sslmode=disable", true},
		{"production name", "postgres://user:pass@localhost/platform?sslmode=disable", false},
		{"malformed", "://bad", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dedicatedTestURL(tc.dsn); got != tc.want {
				t.Fatalf("dedicatedTestURL(%q) = %t, want %t", tc.dsn, got, tc.want)
			}
		})
	}
}

func TestValidateRowsRejectsAppliedGapAndNonAppliedPredecessor(t *testing.T) {
	now := time.Now().UTC()
	for name, rows := range map[string][]Row{
		"gap": {
			{ID: 1, Version: 1, SQLText: "SELECT 1", Status: StatusApplied, ExecutedAt: &now},
			{ID: 3, Version: 3, SQLText: "SELECT 3", Status: StatusApplied, ExecutedAt: &now},
		},
		"failed predecessor": {
			{ID: 1, Version: 1, SQLText: "SELECT 1", Status: StatusFailed, ExecutedAt: &now},
			{ID: 2, Version: 2, SQLText: "SELECT 2", Status: StatusApplied, ExecutedAt: &now},
		},
		"draft predecessor": {
			{ID: 1, Version: 1, SQLText: "SELECT 1", Status: StatusDraft},
			{ID: 2, Version: 2, SQLText: "SELECT 2", Status: StatusApplied, ExecutedAt: &now},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateRows(rows); err == nil {
				t.Fatal("ValidateRows() = nil, want inconsistent legacy history error")
			}
		})
	}
}

func TestValidateRowsRejectsMalformedRecords(t *testing.T) {
	for name, row := range map[string]Row{
		"empty SQL":                 {ID: 1, Version: 1, Status: StatusDraft},
		"unknown status":            {ID: 1, Version: 1, SQLText: "SELECT 1", Status: "MYSTERY"},
		"applied without timestamp": {ID: 1, Version: 1, SQLText: "SELECT 1", Status: StatusApplied},
		"oversized SQL":             {ID: 1, Version: 1, SQLText: strings.Repeat("x", maxLegacySQLBytes+1), Status: StatusDraft},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateRows([]Row{row}); err == nil {
				t.Fatal("ValidateRows() = nil, want malformed legacy row error")
			}
		})
	}
}

func TestLegacyIdentityIsStableAndChecksumCoversSourceFields(t *testing.T) {
	row := Row{ID: 19, Version: 3, Title: "legacy", SQLText: "SELECT 1", Status: StatusFailed, ErrorMessage: "failed", CreatedBy: "7"}
	if got, want := ExecutionID("12", row.ID), ExecutionID("12", row.ID); got == "" || got != want {
		t.Fatalf("ExecutionID() = %q, want stable non-empty ID %q", got, want)
	}
	checksum := SourceChecksum(row)
	changed := row
	changed.ErrorMessage = "different"
	if checksum == "" || checksum == SourceChecksum(changed) {
		t.Fatal("SourceChecksum() did not change when source provenance changed")
	}
}

func TestValidateMappedSourceRejectsDeletedOrAddedRows(t *testing.T) {
	first := Row{ID: 1, Version: 1, Title: "one", SQLText: "SELECT 1", Status: StatusApplied, CreatedBy: "1"}
	second := Row{ID: 2, Version: 2, Title: "two", SQLText: "SELECT 2", Status: StatusDraft, CreatedBy: "1"}
	checksum := map[int64]string{first.ID: SourceChecksum(first), second.ID: SourceChecksum(second)}
	for name, source := range map[string][]Row{
		"deleted source row": {first},
		"new source row":     {first, second, {ID: 3, Version: 3, SQLText: "SELECT 3", Status: StatusDraft}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateMappedSource(source, checksum); err == nil {
				t.Fatal("validateMappedSource() = nil, want source drift error")
			}
		})
	}
}

func TestValidateUnresolvedTargetStateRejectsExistingExecutionGate(t *testing.T) {
	if err := validateUnresolvedTargetState("", ""); err != nil {
		t.Fatalf("empty target gate = %v, want nil", err)
	}
	for _, state := range [][2]string{{"execution-1", ""}, {"", "UNKNOWN"}} {
		if err := validateUnresolvedTargetState(state[0], state[1]); err == nil {
			t.Fatalf("validateUnresolvedTargetState(%q, %q) = nil, want conflict", state[0], state[1])
		}
	}
}

func TestValidateTargetHeadRejectsMalformedEmptyHead(t *testing.T) {
	if err := validateTargetHead(0, "", ""); err != nil {
		t.Fatalf("empty head = %v, want nil", err)
	}
	for _, head := range [][3]string{{"0", "migration-1", ""}, {"0", "", "execution-1"}, {"1", "", "execution-1"}} {
		version, _ := strconv.ParseInt(head[0], 10, 64)
		if err := validateTargetHead(version, head[1], head[2]); err == nil {
			t.Fatalf("validateTargetHead(%v) = nil, want conflict", head)
		}
	}
}

func TestImportedProofMustMatchTheExpectedBaseline(t *testing.T) {
	at := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	event := importedEvent{row: Row{ID: 8, Version: 2, SQLText: "SELECT 1", ExecutedAt: &at}, executionID: "legacy-exec", actorID: "7"}
	proof := importedProof{phase: "NORMAL", attemptID: "legacy-attempt-8", executedSQL: "SELECT 1", actorID: "7", committedAt: at}
	if !matchesImportedProof(proof, event) {
		t.Fatal("matchesImportedProof() rejected matching baseline proof")
	}
	proof.executedSQL = "SELECT 2"
	if matchesImportedProof(proof, event) {
		t.Fatal("matchesImportedProof() accepted mismatched baseline proof")
	}
}

func TestValidateFreshTargetRejectsExistingM2HistoryOrHead(t *testing.T) {
	if err := validateFreshTargetState(0, 0, 0, "", "", "", ""); err != nil {
		t.Fatalf("empty M2 target state = %v, want nil", err)
	}
	for _, state := range []struct {
		history, proofs, version                 int64
		migration, execution, unresolved, reason string
	}{
		{history: 1},
		{proofs: 1},
		{version: 1, migration: "m1", execution: "e1"},
		{execution: "dangling"},
		{unresolved: "e1", reason: "UNKNOWN"},
	} {
		if err := validateFreshTargetState(state.history, state.proofs, state.version, state.migration, state.execution, state.unresolved, state.reason); err == nil {
			t.Fatalf("validateFreshTargetState(%+v) = nil, want conflict", state)
		}
	}
}

func TestValidateM2TableSetAcceptsAbsentOrCompleteOnly(t *testing.T) {
	if err := validateM2TableSet(false, false, false); err != nil {
		t.Fatalf("no M2 tables = %v, want nil", err)
	}
	if err := validateM2TableSet(true, true, true); err != nil {
		t.Fatalf("complete M2 table set = %v, want nil", err)
	}
	for _, tables := range [][3]bool{{true, false, false}, {true, true, false}, {false, false, true}} {
		if err := validateM2TableSet(tables[0], tables[1], tables[2]); err == nil {
			t.Fatalf("validateM2TableSet(%v) = nil, want conflict", tables)
		}
	}
}
