package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/approval"
	"if3110.local/db-platform/internal/config"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/definition"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
	"if3110.local/db-platform/internal/platform"
	"if3110.local/db-platform/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("worker.stopped", "status", "FAILED", "error", err)
		os.Exit(1)
	}
}

func run() error {
	shutdown, err := telemetry.Setup("teras-data-worker", os.Stdout, os.Stderr)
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
	logger := slog.Default()
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	db, err := telemetry.OpenPlatform(cfg.PlatformDatabaseURL)
	if err != nil {
		return fmt.Errorf("open platform database: %w", err)
	}
	defer func() {
		_ = db.Close()
	}()

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()

	if err := db.PingContext(startupCtx); err != nil {
		return fmt.Errorf("connect to platform database: %w", err)
	}
	if err := migrations.Apply(startupCtx, db); err != nil {
		return fmt.Errorf("apply platform migrations: %w", err)
	}
	if err := migrations.VerifyUpToDate(startupCtx, db); err != nil {
		return fmt.Errorf("verify platform migrations: %w", err)
	}

	platformService := platform.NewService(db)
	dbManager, err := database.NewManager(db, platformService, cfg.DatabaseCredentialKey)
	if err != nil {
		return fmt.Errorf("configure database manager: %w", err)
	}
	defer func() {
		_ = dbManager.Close()
	}()
	dbManager.SetExecutorTimeout(cfg.TargetExecutionTimeout)
	stopMetrics, err := telemetry.StartMetrics("teras-data-worker", db, dbManager.PoolStats)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = stopMetrics(ctx)
	}()

	jobStore := jobs.NewPostgresJobStore(db).WithDefaultMaxRetries(cfg.JobMaxRetries)
	definitions, err := definition.NewService(db, platformService)
	if err != nil {
		return fmt.Errorf("configure migration definitions: %w", err)
	}
	approvals, err := approval.NewService(db, platformService, definitions)
	if err != nil {
		return fmt.Errorf("configure operation revalidation: %w", err)
	}
	gates := execution.NewPostgresGateStore(db)
	batchExec := execution.NewBatchExecutor(gates, jobStore).WithBoundaryRevalidator(approvals)
	modeExecutor := execution.NewModeDispatchExecutor(execution.NewOrdinaryExecutor(), batchExec)
	executor := execution.NewRecoveryExecutor(modeExecutor, gates)

	worker, err := execution.NewWorker(execution.WorkerConfig{
		WorkerID:          cfg.WorkerID,
		Concurrency:       cfg.WorkerConcurrency,
		PollInterval:      cfg.WorkerPollInterval,
		LeaseDuration:     cfg.JobLeaseDuration,
		HeartbeatInterval: cfg.JobHeartbeatInterval,
		ExecutionTimeout:  cfg.TargetExecutionTimeout,
		Queue:             jobStore,
		ConnProvider:      dbManager,
		HeadReader:        execution.TargetHeadReader{},
		Revalidator:       approvals,
		Executor:          executor,
		Logger:            logger,
	})
	if err != nil {
		return fmt.Errorf("configure worker: %w", err)
	}

	runCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	logger.Info(
		"worker started",
		slog.String("worker_id", cfg.WorkerID),
		slog.Int("concurrency", cfg.WorkerConcurrency),
		slog.Duration("poll_interval", cfg.WorkerPollInterval),
		slog.Duration("lease_duration", cfg.JobLeaseDuration),
		slog.Duration("heartbeat_interval", cfg.JobHeartbeatInterval),
		slog.Duration("execution_timeout", cfg.TargetExecutionTimeout),
	)

	if err := worker.Run(runCtx); err != nil {
		return err
	}

	logger.Info("worker stopped gracefully", slog.String("worker_id", cfg.WorkerID))
	return nil
}
