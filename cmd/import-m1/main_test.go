package main

import "testing"

func TestParseOptionsDefaultsToDryRun(t *testing.T) {
	opts, err := parseOptions([]string{"--database-id", "12"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.databaseID != "12" || opts.apply {
		t.Fatalf("parseOptions() = %+v, want database 12 and dry-run", opts)
	}
}

func TestParseOptionsRequiresTargetAndAdminForApply(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--database-id", "12", "--apply"},
	} {
		if _, err := parseOptions(args); err == nil {
			t.Fatalf("parseOptions(%v) succeeded, want usage error", args)
		}
	}
	opts, err := parseOptions([]string{"--database-id", "12", "--actor-id", "7", "--apply"})
	if err != nil || !opts.apply || opts.actorID != "7" {
		t.Fatalf("parseOptions(apply) = %+v, %v", opts, err)
	}
}
