package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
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
	validID := func(id string) bool {
		n, err := strconv.ParseInt(id, 10, 64)
		return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
	}
	if flags.NArg() != 0 || !validID(opts.databaseID) || (opts.apply || opts.actorID != "") && !validID(opts.actorID) {
		return options{}, errors.New("usage: import-m1 --database-id ID [--actor-id ADMIN_ID --apply]")
	}
	return opts, nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
}

// Keep the human-readable report on stdout; JSON logs and spans use stderr.
func run(args []string, out, diagnostics io.Writer) (err error) {
	shutdown, err := telemetry.Setup("teras-data-import-m1", diagnostics, diagnostics)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			slog.Error("telemetry.shutdown_failed", "error", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx = telemetry.WithFields(ctx, telemetry.Fields{RequestID: uuid.NewString()})
	ctx, span := telemetry.StartSpan(ctx, "legacy.import")
	started := time.Now()
	mode, stage := "UNKNOWN", "options"
	defer func() {
		if err != nil {
			slog.ErrorContext(ctx, "legacy.import.result", "status", "FAILED", "mode", mode, "stage", stage, "error", err, "duration_ms", time.Since(started).Milliseconds())
		}
		telemetry.FinishSpan(span, err)
	}()
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	mode = "DRY-RUN"
	if opts.apply {
		mode = "APPLY"
	}
	ctx = telemetry.WithFields(ctx, telemetry.Fields{DatabaseID: opts.databaseID, ActorID: opts.actorID})
	span.SetAttributes(attribute.String("database_id", opts.databaseID), attribute.String("actor_id", opts.actorID), attribute.String("import.mode", mode))
	slog.InfoContext(ctx, "legacy.import.started", "status", "STARTED", "mode", mode)
	stage = "configuration"
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	stage = "platform"
	platformDB, err := telemetry.OpenPlatform(cfg.PlatformDatabaseURL)
	if err != nil {
		return fmt.Errorf("open platform database: %w", err)
	}
	defer platformDB.Close()
	stage = "migrations"
	if err := migrations.VerifyUpToDate(ctx, platformDB); err != nil {
		return fmt.Errorf("verify platform migrations (run cmd/migrate first): %w", err)
	}
	stage = "manager"
	service := platform.NewService(platformDB)
	manager, err := database.NewManager(platformDB, service, cfg.DatabaseCredentialKey)
	if err != nil {
		return fmt.Errorf("configure database manager: %w", err)
	}
	defer manager.Close()
	stage = "target"
	targetDB, err := manager.Pool(ctx, contracts.DatabaseID(opts.databaseID))
	if err != nil {
		return fmt.Errorf("open registered target: %w", err)
	}
	stage = "import"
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
	label := "DRY-RUN"
	if opts.apply {
		label = "APPLIED"
	}
	stage = "report"
	_, err = fmt.Fprintf(out, "%s database=%s total=%d applied=%d drafts=%d failed=%d imported=%d fresh=%t\n", label, report.DatabaseID, report.Total, report.Applied, report.Drafts, report.Failed, report.Imported, report.Fresh)
	if err == nil {
		slog.InfoContext(ctx, "legacy.import.result", "status", "SUCCESS", "mode", mode, "total", report.Total, "applied", report.Applied, "drafts", report.Drafts, "failed", report.Failed, "imported", report.Imported, "fresh", report.Fresh, "duration_ms", time.Since(started).Milliseconds())
	}
	return err
}
