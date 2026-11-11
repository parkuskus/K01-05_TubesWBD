package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/internal/telemetry"
)

const (
	defaultBenchmarkRows   = int64(1_000_000)
	maxCalibrateRows       = int64(10_000_000)
	defaultBenchmarkSchema = "perf_benchmark"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	dsnFlag := flag.String("dsn", "", "Disposable PostgreSQL target database DSN (defaults to BENCHMARK_TARGET_DATABASE_URL, BENCHMARK_DATABASE_URL, TARGET_TEST_DATABASE_URL, or TARGET_DATABASE_URL)")
	schemaFlag := flag.String("schema", defaultBenchmarkSchema, "Isolated benchmark schema name (must not be public or if3110_platform)")
	rowsFlag := flag.Int64("rows", defaultBenchmarkRows, "Number of deterministic rows to generate with generate_series(1, N)")
	modeFlag := flag.String("mode", "seed", "Operation mode: seed | reset | calibrate")
	minDurationFlag := flag.Duration("min-duration", 1100*time.Millisecond, "Minimum single full-row UPDATE + COMMIT duration when mode=calibrate")
	flag.Parse()

	if err := run(logger, *dsnFlag, *schemaFlag, *rowsFlag, *modeFlag, *minDurationFlag); err != nil {
		logger.Error("seedbench failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run(logger *slog.Logger, dsn, schema string, rows int64, mode string, minDuration time.Duration) error {
	dsn = resolveDSN(dsn)
	if dsn == "" {
		return errors.New("disposable target DSN is required (-dsn, BENCHMARK_TARGET_DATABASE_URL, BENCHMARK_DATABASE_URL, TARGET_TEST_DATABASE_URL, or TARGET_DATABASE_URL)")
	}
	if err := validateTargetDSN(dsn); err != nil {
		return err
	}
	normalizedSchema, err := validateBenchmarkSchema(schema)
	if err != nil {
		return err
	}
	if rows <= 0 {
		rows = defaultBenchmarkRows
	}

	logger.Info(
		"seedbench connecting to disposable benchmark target",
		slog.String("target", telemetry.RedactPostgresURL(dsn)),
		slog.String("schema", normalizedSchema),
		slog.String("mode", strings.ToLower(strings.TrimSpace(mode))),
		slog.Int64("rows", rows),
	)

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open benchmark target database (%s): %w", telemetry.RedactPostgresURL(dsn), err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping benchmark target database (%s): %w", telemetry.RedactPostgresURL(dsn), err)
	}
	if err := verifyDisposableTarget(ctx, db); err != nil {
		return err
	}

	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "seed":
		start := time.Now()
		if err := seedBenchmarkTable(ctx, db, normalizedSchema, rows); err != nil {
			return err
		}
		logger.Info(
			"benchmark dataset seeded",
			slog.String("schema", normalizedSchema),
			slog.Int64("rows", rows),
			slog.Duration("duration", time.Since(start)),
		)
		return nil

	case "reset":
		start := time.Now()
		if err := resetBenchmarkTable(ctx, db, normalizedSchema, rows); err != nil {
			return err
		}
		logger.Info(
			"benchmark dataset reset to identical baseline",
			slog.String("schema", normalizedSchema),
			slog.Int64("rows", rows),
			slog.Duration("duration", time.Since(start)),
		)
		return nil

	case "calibrate":
		calibratedRows, elapsed, err := calibrateBenchmarkRows(ctx, logger, db, normalizedSchema, rows, minDuration)
		if err != nil {
			return err
		}
		logger.Info(
			"benchmark dataset calibrated and restored to clean initial state",
			slog.String("schema", normalizedSchema),
			slog.Int64("calibrated_rows", calibratedRows),
			slog.Duration("single_update_duration", elapsed),
		)
		return nil

	default:
		return fmt.Errorf("unsupported mode %q (expected seed, reset, or calibrate)", mode)
	}
}

func resolveDSN(explicit string) string {
	return resolveDSNWithLookup(explicit, os.LookupEnv)
}

func resolveDSNWithLookup(explicit string, lookup func(string) (string, bool)) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	for _, envKey := range []string{
		"BENCHMARK_TARGET_DATABASE_URL",
		"BENCHMARK_DATABASE_URL",
		"TARGET_TEST_DATABASE_URL",
		"TARGET_DATABASE_URL",
	} {
		if v, ok := lookup(envKey); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func validateTargetDSN(dsn string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("invalid target DSN (%s): parse error", telemetry.RedactPostgresURL(dsn))
	}
	dbName := strings.ToLower(strings.TrimSpace(cfg.Database))
	switch dbName {
	case "", "platform", "platform_test", "postgres", "template0", "template1":
		return fmt.Errorf("refusing to run seedbench against protected/platform database %q", dbName)
	}
	return nil
}

func validateBenchmarkSchema(schema string) (string, error) {
	trimmed := strings.TrimSpace(schema)
	if trimmed == "" || len(trimmed) > 63 {
		return "", errors.New("benchmark schema name must be between 1 and 63 characters")
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "public", "if3110_platform", "pg_catalog", "information_schema":
		return "", fmt.Errorf("refusing benchmark schema %q: must use an isolated benchmark schema", trimmed)
	}
	if strings.HasPrefix(lower, "pg_") {
		return "", fmt.Errorf("refusing reserved schema %q", trimmed)
	}
	for i, r := range trimmed {
		if i == 0 && !unicode.IsLetter(r) && r != '_' {
			return "", fmt.Errorf("invalid schema identifier %q", trimmed)
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return "", fmt.Errorf("invalid schema identifier %q", trimmed)
		}
	}
	return trimmed, nil
}

func verifyDisposableTarget(ctx context.Context, db *sql.DB) error {
	var hasPlatformMigrations, hasMigrationDefs, hasConnections sql.NullString
	err := db.QueryRowContext(
		ctx,
		`SELECT
			to_regclass('platform_schema_migrations')::text,
			to_regclass('migration_definitions')::text,
			to_regclass('database_connections')::text`,
	).Scan(&hasPlatformMigrations, &hasMigrationDefs, &hasConnections)
	if err != nil {
		return fmt.Errorf("inspect target database safety: %w", err)
	}
	if hasPlatformMigrations.Valid || hasMigrationDefs.Valid || hasConnections.Valid {
		return errors.New("refusing to run seedbench against a database containing platform metadata tables")
	}
	return nil
}

func benchmarkTableIdent(schema string) string {
	return pgx.Identifier{schema, "bench_orders"}.Sanitize()
}

func benchmarkFullUpdateSQL(schema string) string {
	return fmt.Sprintf(
		`UPDATE %s SET status = 'RECONCILED_V2', amount_cents = amount_cents + 100, loyalty_tier = 'GOLD', updated_flag = TRUE`,
		benchmarkTableIdent(schema),
	)
}

func seedBenchmarkTable(ctx context.Context, db *sql.DB, schema string, totalRows int64) error {
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	table := benchmarkTableIdent(schema)

	createSchemaAndTableSQL := fmt.Sprintf(`
		CREATE SCHEMA IF NOT EXISTS %s;

		DROP TABLE IF EXISTS %s;

		CREATE TABLE %s (
			id BIGINT PRIMARY KEY,
			customer_code TEXT NOT NULL,
			amount_cents BIGINT NOT NULL,
			status TEXT NOT NULL,
			loyalty_tier TEXT NOT NULL DEFAULT 'STANDARD',
			updated_flag BOOLEAN NOT NULL DEFAULT FALSE
		);`, quotedSchema, table, table)
	if _, err := db.ExecContext(ctx, createSchemaAndTableSQL); err != nil {
		return fmt.Errorf("create %s: %w", table, err)
	}

	insertSeriesSQL := fmt.Sprintf(`
		INSERT INTO %s (
			id,
			customer_code,
			amount_cents,
			status,
			loyalty_tier,
			updated_flag
		)
		SELECT
			gs AS id,
			'CUST-' || lpad(((gs %% 100000) + 1)::text, 6, '0') AS customer_code,
			((gs * 37) %% 500000) + 1000 AS amount_cents,
			CASE
				WHEN gs %% 10 = 0 THEN 'CANCELLED'
				ELSE 'SETTLED'
			END AS status,
			'STANDARD' AS loyalty_tier,
			FALSE AS updated_flag
		FROM generate_series(1, $1::bigint) AS gs
	`, table)
	if _, err := db.ExecContext(ctx, insertSeriesSQL, totalRows); err != nil {
		return fmt.Errorf("populate %s via generate_series(1, %d): %w", table, totalRows, err)
	}

	createIndexesSQL := fmt.Sprintf(`
		CREATE INDEX bench_orders_status_id_idx
			ON %s (status, id);

		CREATE INDEX bench_orders_loyalty_tier_idx
			ON %s (loyalty_tier, customer_code);
	`, table, table)
	if _, err := db.ExecContext(ctx, createIndexesSQL); err != nil {
		return fmt.Errorf("create %s indexes: %w", table, err)
	}

	if _, err := db.ExecContext(ctx, `VACUUM ANALYZE `+table); err != nil {
		return fmt.Errorf("vacuum analyze %s: %w", table, err)
	}
	return nil
}

// resetBenchmarkTable rebuilds the benchmark table inside the isolated benchmark
// schema with identical initial rows, identical B-tree indexes, and zero dead-tuple bloat.
func resetBenchmarkTable(ctx context.Context, db *sql.DB, schema string, totalRows int64) error {
	return seedBenchmarkTable(ctx, db, schema, totalRows)
}

func calibrateBenchmarkRows(
	ctx context.Context,
	logger *slog.Logger,
	db *sql.DB,
	schema string,
	initialRows int64,
	minDuration time.Duration,
) (int64, time.Duration, error) {
	if minDuration <= 0 {
		minDuration = 1100 * time.Millisecond
	}
	rows := initialRows
	if rows <= 0 {
		rows = defaultBenchmarkRows
	}

	updateSQL := benchmarkFullUpdateSQL(schema)
	for {
		if err := seedBenchmarkTable(ctx, db, schema, rows); err != nil {
			return 0, 0, err
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return 0, 0, fmt.Errorf("begin calibration tx: %w", err)
		}

		start := time.Now()
		res, err := tx.ExecContext(ctx, updateSQL)
		if err != nil {
			_ = tx.Rollback()
			return 0, 0, fmt.Errorf("calibration single full-row update: %w", err)
		}
		affected, _ := res.RowsAffected()
		if err := tx.Commit(); err != nil {
			return 0, 0, fmt.Errorf("commit calibration tx: %w", err)
		}
		elapsed := time.Since(start)

		logger.Info(
			"calibration probe finished",
			slog.String("schema", schema),
			slog.Int64("rows", rows),
			slog.Int64("affected_rows", affected),
			slog.Duration("elapsed", elapsed),
			slog.Duration("target_min_duration", minDuration),
		)

		if elapsed >= minDuration || rows >= maxCalibrateRows {
			if err := resetBenchmarkTable(ctx, db, schema, rows); err != nil {
				return 0, 0, err
			}
			return rows, elapsed, nil
		}

		nextRows := rows * 2
		if elapsed > 100*time.Millisecond {
			ratio := float64(minDuration) / float64(elapsed)
			scaled := int64(float64(rows) * ratio * 1.25)
			if scaled > rows {
				nextRows = scaled
			}
		}
		if nextRows > maxCalibrateRows {
			nextRows = maxCalibrateRows
		}
		rows = nextRows
	}
}
