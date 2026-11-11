package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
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
	return runWithIO(args, out, os.Stderr, os.Stderr)
}

func runWithIO(args []string, out, logOut, traceOut io.Writer) error {
	shutdown, err := telemetry.Setup("teras-data-import-m1", logOut, traceOut)
	if err != nil {
		return fmt.Errorf("configure telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := shutdown(shutdownCtx); shutdownErr != nil {
			slog.Error("telemetry.shutdown_failed", "error", shutdownErr)
		}
	}()

	return executeImport(context.Background(), args, out)
}

func executeImport(ctx context.Context, args []string, out io.Writer) (runErr error) {
	opts, err := parseOptions(args)
	if err != nil {
		slog.ErrorContext(ctx, "import_m1.invalid_options", "status", "FAILED", "error", err)
		return err
	}

	mode := "DRY-RUN"
	if opts.apply {
		mode = "APPLY"
	}

	ctx = telemetry.WithFields(ctx, telemetry.Fields{
		ActorID:    opts.actorID,
		DatabaseID: opts.databaseID,
	})
	ctx, span := telemetry.StartSpan(ctx, "import_m1.run")
	defer func() {
		telemetry.FinishSpan(span, runErr)
	}()

	slog.InfoContext(ctx, "import_m1.start", "mode", mode, "status", "STARTED")

	cfg, err := config.Load()
	if err != nil {
		slog.ErrorContext(ctx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return err
	}
	platformDB, err := telemetry.OpenPlatform(cfg.PlatformDatabaseURL)
	if err != nil {
		slog.ErrorContext(ctx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return fmt.Errorf("open platform database: %w", err)
	}
	defer platformDB.Close()

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if err := migrations.VerifyUpToDate(runCtx, platformDB); err != nil {
		slog.ErrorContext(runCtx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return fmt.Errorf("verify platform migrations (run cmd/migrate first): %w", err)
	}
	service := platform.NewService(platformDB)
	manager, err := database.NewManager(platformDB, service, cfg.DatabaseCredentialKey)
	if err != nil {
		slog.ErrorContext(runCtx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return fmt.Errorf("configure database manager: %w", err)
	}
	defer manager.Close()

	targetDB, err := manager.Pool(runCtx, contracts.DatabaseID(opts.databaseID))
	if err != nil {
		slog.ErrorContext(runCtx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return fmt.Errorf("open registered target: %w", err)
	}
	importer, err := legacy.NewImporter(platformDB)
	if err != nil {
		slog.ErrorContext(runCtx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return err
	}
	var report legacy.Report
	if opts.apply {
		report, err = importer.Apply(runCtx, opts.databaseID, targetDB, opts.actorID)
	} else {
		report, err = importer.Preview(runCtx, opts.databaseID, targetDB)
	}
	if err != nil {
		slog.ErrorContext(runCtx, "import_m1.failed", "mode", mode, "status", "FAILED", "error", err)
		return err
	}

	resultMode := "DRY-RUN"
	if opts.apply {
		resultMode = "APPLIED"
	}
	slog.InfoContext(
		runCtx,
		"import_m1.completed",
		"mode", resultMode,
		"status", "SUCCESS",
		"total", report.Total,
		"applied", report.Applied,
		"drafts", report.Drafts,
		"failed", report.Failed,
		"imported", report.Imported,
		"fresh", report.Fresh,
	)
	_, err = fmt.Fprintf(
		out,
		"%s database=%s total=%d applied=%d drafts=%d failed=%d imported=%d fresh=%t\n",
		resultMode,
		report.DatabaseID,
		report.Total,
		report.Applied,
		report.Drafts,
		report.Failed,
		report.Imported,
		report.Fresh,
	)
	return err
}
