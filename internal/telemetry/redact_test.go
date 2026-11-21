package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMigrationAuditSQLKeepsSnapshotAndOtherFieldsStayRedacted(t *testing.T) {
	var output bytes.Buffer
	query := "SELECT 'literal'; -- exact snapshot\n" + strings.Repeat(" ", 5000)
	NewLogger(&output).InfoContext(context.Background(), "migration.audit", "migration_sql_snapshot", MigrationSQLSnapshot(query),
		"query", query, "password", "connection-password", "encryption_key", "encryption-secret", "cookie", "session-cookie", "session", "session-value")
	var entry map[string]any
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["migration_sql_snapshot"] != query {
		t.Fatal("audit SQL was changed or truncated")
	}
	for _, key := range []string{"password", "encryption_key", "cookie", "session"} {
		if entry[key] != redacted {
			t.Fatalf("%s was not redacted", key)
		}
	}
	if strings.Contains(entry["query"].(string), "literal") {
		t.Fatal("general query redaction changed")
	}
	output.Reset()
	NewLogger(&output).Info("untyped", "migration_sql_snapshot", query)
	if strings.Contains(output.String(), "literal") {
		t.Fatal("untyped audit field bypassed redaction")
	}
}

func TestRedactSQL(t *testing.T) {
	for _, tc := range []struct{ name, query, want string }{
		{"parameters", "SELECT $1, $2 FROM items WHERE id=123", "SELECT $1, $2 FROM items WHERE id=?"},
		{"strings", "SELECT 'private-literal', 'private-''quote', E'private-escape'", "SELECT ?, ?, E?"},
		{"dollar quotes", "DO $body$ BEGIN RAISE NOTICE 'private-body'; END $body$; SELECT $$private-value$$", "DO ?; SELECT ?"},
		{"comments", "SELECT /* private-comment /* private-nested */ */ 1 -- private-tail\n", "SELECT ?"},
		{"identifiers", `SELECT "private-identifier" FROM "private-table"`, "SELECT ? FROM ?"},
		{"unterminated string", "SELECT 'private-unclosed", "SELECT ?"},
		{"unterminated dollar", "SELECT $body$private-unclosed", "SELECT ?"},
		{"ambiguous escaping", `SELECT 'private-backslash\', 'private-next'`, redacted},
		{"escape string", `SELECT E'private-backslash\'private-next'`, redacted},
		{"unicode", "SELECT 私密 FROM items", redacted},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSQL(tc.query)
			if got != tc.want || strings.Contains(got, "private-") {
				t.Fatalf("redacted query = %q, want %q", got, tc.want)
			}
			if again := RedactSQL(got); again != got {
				t.Fatalf("redaction is not stable: %q became %q", got, again)
			}
		})
	}
}

func TestRedactPostgresURL(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
		leak string
	}{
		{
			name: "uri with password",
			raw:  "postgres://platform_app:super_secret_pw@localhost:5432/target_test_a?sslmode=disable",
			want: "postgres://platform_app:REDACTED@localhost:5432/target_test_a?sslmode=disable",
			leak: "super_secret_pw",
		},
		{
			name: "uri with query password",
			raw:  "postgresql://app@localhost:5432/target_test_a?password=topsecret&sslmode=disable",
			want: "postgresql://app@localhost:5432/target_test_a?password=REDACTED&sslmode=disable",
			leak: "topsecret",
		},
		{
			name: "uri without password",
			raw:  "postgres://platform_app@localhost:5432/target_test_a?sslmode=disable",
			want: "postgres://platform_app@localhost:5432/target_test_a?sslmode=disable",
		},
		{
			name: "libpq keyword value",
			raw:  "host=localhost port=5432 user=app password='my secret pw' dbname=target_test_a",
			want: "host=localhost port=5432 user=app password=REDACTED dbname=target_test_a",
			leak: "my secret pw",
		},
		{
			name: "libpq whitespace around equals",
			raw:  "host=localhost password = 'synthetic secret' dbname=target_test_a",
			want: "host=localhost password = REDACTED dbname=target_test_a",
			leak: "synthetic",
		},
		{
			name: "libpq escaped space",
			raw:  `host=localhost password=synthetic\ secret dbname=target_test_a`,
			want: "host=localhost password=REDACTED dbname=target_test_a",
			leak: "secret",
		},
		{
			name: "libpq escaped quote",
			raw:  `host=localhost password = 'synthetic\' secret' dbname=target_test_a`,
			want: "host=localhost password = REDACTED dbname=target_test_a",
			leak: "secret",
		},
		{
			name: "malformed keyword DSN fails closed",
			raw:  "host=localhost password synthetic-secret",
			want: redacted,
			leak: "synthetic-secret",
		},
		{
			name: "malformed uri still redacts credentials",
			raw:  "postgres://user:bad%zzpw@localhost:5432/target_test_a",
			leak: "bad%zzpw",
		},
		{
			name: "malformed uri hides query credentials too",
			raw:  "postgres://user:bad%zzpw@localhost/target_test_a?password=synthetic-secret",
			want: redacted,
			leak: "synthetic-secret",
		},
		{
			name: "empty",
			raw:  "   ",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactPostgresURL(tc.raw)
			if tc.leak != "" && strings.Contains(got, tc.leak) {
				t.Fatalf("RedactPostgresURL(%q) leaked secret %q in %q", tc.raw, tc.leak, got)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("RedactPostgresURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
