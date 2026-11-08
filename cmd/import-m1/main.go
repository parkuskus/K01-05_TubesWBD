package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/config"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/legacy"
	"if3110.local/db-platform/internal/platform"
	"if3110.local/db-platform/internal/telemetry"
)

type options struct {
	databaseID string
	actorID    string
	apply      bool
}

func parseOptions(args []string) (options, error) {
	var opts options
	flags := flag.NewFlagSet("import-m1", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opts.databaseID, "database-id", "", "registered target database ID")
	flags.StringVar(&opts.actorID, "actor-id", "", "platform admin user ID (required with --apply)")
	flags.BoolVar(&opts.apply, "apply", false, "write imported baseline; default is dry-run")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() != 0 || opts.databaseID == "" || opts.apply && opts.actorID == "" {
		return options{}, errors.New("usage: import-m1 --database-id ID [--actor-id ADMIN_ID --apply]")
	}
	return opts, nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	platformDB, err := telemetry.OpenPlatform(cfg.PlatformDatabaseURL)
	if err != nil {
		return fmt.Errorf("open platform database: %w", err)
	}
	defer platformDB.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := migrations.VerifyUpToDate(ctx, platformDB); err != nil {
		return fmt.Errorf("verify platform migrations (run cmd/migrate first): %w", err)
	}
	service := platform.NewService(platformDB)
	manager, err := database.NewManager(platformDB, service, cfg.DatabaseCredentialKey)
	if err != nil {
		return fmt.Errorf("configure database manager: %w", err)
	}
	defer manager.Close()
	targetDB, err := manager.Pool(ctx, contracts.DatabaseID(opts.databaseID))
	if err != nil {
		return fmt.Errorf("open registered target: %w", err)
	}
	importer, err := legacy.NewImporter(platformDB)
	if err != nil {
		return err
	}
	var report legacy.Report
	if opts.apply {
		report, err = importer.Apply(ctx, opts.databaseID, targetDB, opts.actorID)
	} else {
		report, err = importer.Preview(ctx, opts.databaseID, targetDB)
	}
	if err != nil {
		return err
	}
	mode := "DRY-RUN"
	if opts.apply {
		mode = "APPLIED"
	}
	_, err = fmt.Fprintf(out, "%s database=%s total=%d applied=%d drafts=%d failed=%d imported=%d fresh=%t\n", mode, report.DatabaseID, report.Total, report.Applied, report.Drafts, report.Failed, report.Imported, report.Fresh)
	return err
}
