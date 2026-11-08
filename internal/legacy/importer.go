package legacy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/definition"
	"if3110.local/db-platform/internal/execution"
)

var (
	ErrInvalidImportInput = errors.New("invalid legacy import input")
	ErrImportNotAdmin     = errors.New("legacy import requires a platform admin")
	ErrSourceChanged      = errors.New("legacy source changed after import")
	ErrImportConflict     = errors.New("legacy import conflicts with existing M2 data")
)

type Report struct {
	DatabaseID string
	Total      int
	Applied    int
	Drafts     int
	Failed     int
	Imported   int
	Fresh      bool
}

type Importer struct{ platformDB *sql.DB }

func NewImporter(platformDB *sql.DB) (*Importer, error) {
	if platformDB == nil {
		return nil, ErrInvalidImportInput
	}
	return &Importer{platformDB: platformDB}, nil
}

func (i *Importer) Preview(ctx context.Context, databaseID string, targetDB *sql.DB) (Report, error) {
	if err := validateInput(databaseID, targetDB); err != nil {
		return Report{}, err
	}
	report := Report{DatabaseID: databaseID}
	rows, exists, err := readRows(ctx, targetDB)
	if err != nil {
		return Report{}, err
	}
	if err := i.checkPlatformState(ctx, contracts.DatabaseID(databaseID), rows); err != nil {
		return Report{}, err
	}
	if !exists {
		report.Fresh = true
		return report, nil
	}
	if err := ValidateRows(rows); err != nil {
		return Report{}, err
	}
	if len(rows) == 0 {
		if err := validateEmptyM2TargetIfPresent(ctx, targetDB); err != nil {
			return Report{}, err
		}
	}
	return summarize(databaseID, rows), nil
}

// Apply imports one target. The caller must stop M1 writers first; the target
// lock and source-table share lock prevent M2 workers and M1 writes racing import.
func (i *Importer) Apply(ctx context.Context, databaseID string, targetDB *sql.DB, actorID string) (Report, error) {
	if err := validateInput(databaseID, targetDB); err != nil {
		return Report{}, err
	}
	dbID := contracts.DatabaseID(databaseID)
	actor := contracts.UserID(actorID)
	if !validPositiveID(actorID) {
		return Report{}, ErrInvalidImportInput
	}
	var isAdmin bool
	if err := i.platformDB.QueryRowContext(ctx, `SELECT is_platform_admin FROM users WHERE id=$1`, actorID).Scan(&isAdmin); err != nil || !isAdmin {
		return Report{}, ErrImportNotAdmin
	}
	conn, err := targetDB.Conn(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("connect to legacy target: %w", err)
	}
	lock, err := execution.AcquireTargetSessionLock(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return Report{}, err
	}
	defer lock.Release(ctx)
	targetConn := lock.Conn()

	var schemaExists bool
	if err := targetConn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='if3110_platform')`).Scan(&schemaExists); err != nil {
		return Report{}, fmt.Errorf("inspect legacy target schema: %w", err)
	}
	if !schemaExists {
		if err := i.checkPlatformState(ctx, dbID, nil); err != nil {
			return Report{}, err
		}
		return Report{DatabaseID: databaseID, Fresh: true}, nil
	}
	var tableExists bool
	if err := targetConn.QueryRowContext(ctx, `SELECT to_regclass('if3110_platform.migration_history') IS NOT NULL`).Scan(&tableExists); err != nil {
		return Report{}, fmt.Errorf("inspect legacy history table: %w", err)
	}
	if !tableExists {
		var m2Exists bool
		if err := targetConn.QueryRowContext(ctx, `SELECT to_regclass('if3110_platform.migration_history_v2') IS NOT NULL`).Scan(&m2Exists); err != nil {
			return Report{}, fmt.Errorf("inspect M2 target history: %w", err)
		}
		if m2Exists {
			if err := i.checkPlatformState(ctx, dbID, nil); err != nil {
				return Report{}, err
			}
			if err := validateEmptyM2Target(ctx, targetConn); err != nil {
				return Report{}, err
			}
			return Report{DatabaseID: databaseID, Fresh: true}, nil
		}
		return Report{}, fmt.Errorf("%w: legacy schema exists without migration_history", ErrInconsistentHistory)
	}
	targetTx, err := targetConn.BeginTx(ctx, nil)
	if err != nil {
		return Report{}, fmt.Errorf("begin legacy target snapshot: %w", err)
	}
	defer targetTx.Rollback()
	if _, err := targetTx.ExecContext(ctx, `LOCK TABLE if3110_platform.migration_history IN SHARE MODE`); err != nil {
		return Report{}, fmt.Errorf("lock legacy history for import: %w", err)
	}
	rows, err := readRowsFrom(ctx, targetTx)
	if err != nil {
		return Report{}, err
	}
	if err := ValidateRows(rows); err != nil {
		return Report{}, err
	}
	if len(rows) == 0 {
		if err := validateEmptyM2TargetIfPresent(ctx, targetTx); err != nil {
			return Report{}, err
		}
	}
	if err := i.checkPlatformState(ctx, dbID, rows); err != nil {
		return Report{}, err
	}
	report := summarize(databaseID, rows)
	if len(rows) == 0 {
		return report, targetTx.Commit()
	}
	if err := preflightFirstImport(ctx, i.platformDB, targetTx, dbID); err != nil {
		return Report{}, err
	}
	if err := i.preparePlatform(ctx, dbID, actor, rows); err != nil {
		return Report{}, err
	}
	mapped, err := i.mappings(ctx, dbID)
	if err != nil {
		return Report{}, err
	}
	if err := importTargetRows(ctx, targetTx, dbID, rows, mapped); err != nil {
		return Report{}, err
	}
	if err := targetTx.Commit(); err != nil {
		return Report{}, fmt.Errorf("commit target legacy baseline: %w", err)
	}
	if _, err := i.platformDB.ExecContext(ctx, `UPDATE legacy_migration_map SET import_state='IMPORTED', imported_at=COALESCE(imported_at,NOW()) WHERE database_id=$1`, databaseID); err != nil {
		return Report{}, fmt.Errorf("mark legacy mapping imported: %w", err)
	}
	report.Imported = len(rows)
	return report, nil
}

func validateInput(databaseID string, targetDB *sql.DB) error {
	if targetDB == nil || !validPositiveID(databaseID) {
		return ErrInvalidImportInput
	}
	return nil
}

func validPositiveID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

type rowQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRows(ctx context.Context, db *sql.DB) ([]Row, bool, error) {
	var schemaExists, tableExists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='if3110_platform')`).Scan(&schemaExists); err != nil {
		return nil, false, err
	}
	if !schemaExists {
		return nil, false, nil
	}
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('if3110_platform.migration_history') IS NOT NULL`).Scan(&tableExists); err != nil {
		return nil, false, err
	}
	if !tableExists {
		var m2Exists bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass('if3110_platform.migration_history_v2') IS NOT NULL`).Scan(&m2Exists); err != nil {
			return nil, false, err
		}
		if m2Exists {
			if err := validateEmptyM2Target(ctx, db); err != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: legacy schema exists without migration_history", ErrInconsistentHistory)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin legacy preview snapshot: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE if3110_platform.migration_history IN SHARE MODE`); err != nil {
		return nil, false, fmt.Errorf("lock legacy history for preview: %w", err)
	}
	rows, err := readRowsFrom(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("finish legacy preview snapshot: %w", err)
	}
	return rows, true, err
}

func readRowsFrom(ctx context.Context, q rowQueryer) ([]Row, error) {
	result, err := q.QueryContext(ctx, `SELECT id,version,title,sql_text,status,created_by,executed_by,error_message,created_at,updated_at,executed_at FROM if3110_platform.migration_history ORDER BY version,id`)
	if err != nil {
		return nil, fmt.Errorf("read M1 migration history: %w", err)
	}
	defer result.Close()
	items := make([]Row, 0)
	for result.Next() {
		var row Row
		var status string
		var executedAt sql.NullTime
		if err := result.Scan(&row.ID, &row.Version, &row.Title, &row.SQLText, &status, &row.CreatedBy, &row.ExecutedBy, &row.ErrorMessage, &row.CreatedAt, &row.UpdatedAt, &executedAt); err != nil {
			return nil, fmt.Errorf("scan M1 migration history: %w", err)
		}
		row.Status = Status(status)
		if executedAt.Valid {
			at := executedAt.Time.UTC()
			row.ExecutedAt = &at
		}
		items = append(items, row)
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("iterate M1 migration history: %w", err)
	}
	return items, nil
}

func summarize(databaseID string, rows []Row) Report {
	report := Report{DatabaseID: databaseID, Total: len(rows)}
	for _, row := range rows {
		switch row.Status {
		case StatusApplied:
			report.Applied++
		case StatusDraft:
			report.Drafts++
		case StatusFailed:
			report.Failed++
		}
	}
	return report
}

func (i *Importer) checkPlatformState(ctx context.Context, databaseID contracts.DatabaseID, rows []Row) error {
	var targetExists bool
	if err := i.platformDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM database_connections WHERE id=$1)`, databaseID).Scan(&targetExists); err != nil {
		return fmt.Errorf("verify registered target: %w", err)
	}
	if !targetExists {
		return ErrInvalidImportInput
	}
	var unmappedDefinitions int
	if err := i.platformDB.QueryRowContext(ctx, `SELECT count(*) FROM migration_definitions d WHERE d.database_id=$1 AND NOT EXISTS (SELECT 1 FROM legacy_migration_map m WHERE m.database_id=d.database_id AND m.migration_id=d.id)`, databaseID).Scan(&unmappedDefinitions); err != nil {
		return fmt.Errorf("check existing M2 definitions: %w", err)
	}
	if unmappedDefinitions != 0 {
		return ErrImportConflict
	}
	currentChecksums := make(map[int64]string)
	mapped, err := i.platformDB.QueryContext(ctx, `SELECT legacy_row_id,source_checksum FROM legacy_migration_map WHERE database_id=$1`, databaseID)
	if err != nil {
		return fmt.Errorf("check prior legacy import: %w", err)
	}
	defer mapped.Close()
	for mapped.Next() {
		var rowID int64
		var checksum string
		if err := mapped.Scan(&rowID, &checksum); err != nil {
			return fmt.Errorf("scan prior legacy import: %w", err)
		}
		currentChecksums[rowID] = checksum
	}
	if err := mapped.Err(); err != nil {
		return fmt.Errorf("iterate prior legacy import: %w", err)
	}
	return validateMappedSource(rows, currentChecksums)
}

func validateMappedSource(rows []Row, mappedChecksums map[int64]string) error {
	if len(mappedChecksums) == 0 {
		return nil
	}
	current := make(map[int64]Row, len(rows))
	for _, row := range rows {
		current[row.ID] = row
	}
	for rowID, checksum := range mappedChecksums {
		row, exists := current[rowID]
		if !exists || SourceChecksum(row) != checksum {
			return fmt.Errorf("%w: M1 row %d", ErrSourceChanged, rowID)
		}
	}
	if len(current) != len(mappedChecksums) {
		return fmt.Errorf("%w: M1 history row set changed", ErrSourceChanged)
	}
	return nil
}

type mappedRow struct {
	Row
	MigrationID     int64
	LegacyExecution string
	ImportState     string
	SourceChecksum  string
}

func (i *Importer) preparePlatform(ctx context.Context, databaseID contracts.DatabaseID, actorID contracts.UserID, rows []Row) error {
	tx, err := i.platformDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin legacy platform import: %w", err)
	}
	defer tx.Rollback()
	var connectionRevision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM database_connections WHERE id=$1 FOR UPDATE`, databaseID).Scan(&connectionRevision); err != nil {
		return fmt.Errorf("resolve legacy target connection: %w", err)
	}
	var unmappedDefinitions int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM migration_definitions d WHERE d.database_id=$1 AND NOT EXISTS (SELECT 1 FROM legacy_migration_map m WHERE m.database_id=d.database_id AND m.migration_id=d.id)`, databaseID).Scan(&unmappedDefinitions); err != nil {
		return fmt.Errorf("check existing M2 definitions: %w", err)
	}
	if unmappedDefinitions != 0 {
		return ErrImportConflict
	}
	for _, row := range rows {
		checksum := SourceChecksum(row)
		var existing mappedRow
		err := tx.QueryRowContext(ctx, `SELECT migration_id,legacy_execution_id,source_checksum,import_state FROM legacy_migration_map WHERE database_id=$1 AND legacy_row_id=$2 FOR UPDATE`, databaseID, row.ID).Scan(&existing.MigrationID, &existing.LegacyExecution, &existing.SourceChecksum, &existing.ImportState)
		if err == nil {
			if existing.SourceChecksum != checksum {
				return fmt.Errorf("%w: M1 row %d", ErrSourceChanged, row.ID)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read legacy mapping: %w", err)
		}
		input := legacyDefinitionInput(row)
		title := strings.TrimSpace(row.Title)
		if title == "" {
			title = fmt.Sprintf("Legacy M1 migration v%d", row.Version)
		}
		input.Title = title
		var migrationID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO migration_definitions(database_id,connection_revision,version,title,state,created_by,attempted_at,created_at,updated_at) VALUES($1,$2,$3,$4,'DRAFT',$5,NULL,$6,$6) RETURNING id`, databaseID, connectionRevision, row.Version, title, actorID, row.CreatedAt).Scan(&migrationID); err != nil {
			return fmt.Errorf("create imported migration definition: %w", err)
		}
		checksumForDefinition := definition.ChecksumFor(databaseID, connectionRevision, input)
		if _, err := tx.ExecContext(ctx, `INSERT INTO migration_revisions(migration_id,revision,up_sql,down_sql,irreversible,reason,mode,batch_plan,notes,checksum,created_at) VALUES($1,1,$2,'',true,$3,'NORMAL','{}'::jsonb,$4,$5,$6)`, migrationID, row.SQLText, input.Reason, input.Notes, checksumForDefinition, row.CreatedAt); err != nil {
			return fmt.Errorf("create imported migration revision: %w", err)
		}
		state := "IMPORTED"
		var importedAt any = time.Now().UTC()
		if row.Status == StatusApplied {
			state, importedAt = "PREPARED", nil
			if _, err := tx.ExecContext(ctx, `UPDATE migration_definitions SET state='LOCKED',attempted_at=$2,updated_at=$2 WHERE id=$1`, migrationID, row.ExecutedAt); err != nil {
				return fmt.Errorf("lock imported APPLIED definition: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO legacy_migration_map(database_id,legacy_row_id,legacy_version,legacy_status,source_checksum,migration_id,legacy_execution_id,import_state,legacy_created_by,legacy_executed_by,legacy_error_message,legacy_created_at,legacy_updated_at,legacy_executed_at,imported_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, databaseID, row.ID, row.Version, row.Status, checksum, migrationID, ExecutionID(string(databaseID), row.ID), state, row.CreatedBy, row.ExecutedBy, row.ErrorMessage, nullableTime(row.CreatedAt), nullableTime(row.UpdatedAt), nullableTimePtr(row.ExecutedAt), importedAt); err != nil {
			return fmt.Errorf("record legacy migration mapping: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy platform import: %w", err)
	}
	return nil
}

func legacyDefinitionInput(row Row) definition.Input {
	label := strings.ToLower(string(row.Status))
	return definition.Input{
		Title: row.Title, UpSQL: row.SQLText, Irreversible: true,
		Reason: fmt.Sprintf("Imported from M1 %s row; rollback is unavailable until its down SQL or irreversible status is reviewed.", label),
		Mode:   "NORMAL", BatchPlan: []byte(`{}`),
		Notes: fmt.Sprintf("Imported from M1 row %d (status %s); original actor, timestamps, and failure details are in legacy_migration_map.", row.ID, row.Status),
	}
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func nullableTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

func (i *Importer) mappings(ctx context.Context, databaseID contracts.DatabaseID) (map[int64]mappedRow, error) {
	rows, err := i.platformDB.QueryContext(ctx, `SELECT legacy_row_id,legacy_version,legacy_status,source_checksum,migration_id,legacy_execution_id,import_state,legacy_created_by,legacy_executed_by,legacy_error_message,legacy_created_at,legacy_executed_at FROM legacy_migration_map WHERE database_id=$1 ORDER BY legacy_version`, databaseID)
	if err != nil {
		return nil, fmt.Errorf("read legacy migration mappings: %w", err)
	}
	defer rows.Close()
	mapped := make(map[int64]mappedRow)
	for rows.Next() {
		var item mappedRow
		var status string
		var createdAt, executedAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.Version, &status, &item.SourceChecksum, &item.MigrationID, &item.LegacyExecution, &item.ImportState, &item.CreatedBy, &item.ExecutedBy, &item.ErrorMessage, &createdAt, &executedAt); err != nil {
			return nil, fmt.Errorf("scan legacy migration mapping: %w", err)
		}
		item.Status = Status(status)
		if createdAt.Valid {
			item.CreatedAt = createdAt.Time
		}
		if executedAt.Valid {
			at := executedAt.Time
			item.ExecutedAt = &at
		}
		mapped[item.ID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate legacy migration mappings: %w", err)
	}
	return mapped, nil
}

type importedEvent struct {
	row          Row
	migrationID  int64
	executionID  string
	headBefore   string
	actorID      string
	revisionID   string
	jobID        string
	requestID    string
	planChecksum string
}

func importTargetRows(ctx context.Context, target *sql.Tx, databaseID contracts.DatabaseID, rows []Row, mapped map[int64]mappedRow) error {
	events := make([]importedEvent, 0)
	headBefore := ""
	for _, row := range rows {
		if row.Status != StatusApplied {
			continue
		}
		mapping, ok := mapped[row.ID]
		if !ok || mapping.SourceChecksum != SourceChecksum(row) {
			return fmt.Errorf("%w: mapping missing or stale for M1 row %d", ErrSourceChanged, row.ID)
		}
		actorID := row.ExecutedBy
		if strings.TrimSpace(actorID) == "" {
			actorID = row.CreatedBy
		}
		if strings.TrimSpace(actorID) == "" {
			actorID = "legacy:unknown"
		}
		event := importedEvent{
			row: row, migrationID: mapping.MigrationID, executionID: mapping.LegacyExecution,
			headBefore: headBefore, actorID: actorID,
			revisionID: fmt.Sprintf("%d:1", mapping.MigrationID),
			jobID:      fmt.Sprintf("legacy-job-%d", row.ID), requestID: fmt.Sprintf("legacy-request-%d", row.ID),
			planChecksum: SourceChecksum(row),
		}
		events = append(events, event)
		headBefore = event.executionID
	}
	if err := ensureLegacyTargetM2Schema(ctx, target); err != nil {
		return err
	}
	existing, err := readExistingLegacyEvents(ctx, target)
	if err != nil {
		return err
	}
	expected := make(map[string]importedEvent, len(events))
	for _, event := range events {
		expected[event.executionID] = event
	}
	for id, event := range existing {
		want, ok := expected[id]
		if !ok || !sameImportedEvent(event, want) {
			return fmt.Errorf("%w: target history contains unexpected event %s", ErrImportConflict, id)
		}
	}
	var headVersion int64
	var headMigrationID, headExecutionID, unresolvedExecutionID, unresolvedReason string
	if err := target.QueryRowContext(ctx, `SELECT active_head_version,active_head_migration_id,active_head_execution_id,unresolved_execution_id,unresolved_reason FROM if3110_platform.database_migration_state WHERE singleton_id=1`).Scan(&headVersion, &headMigrationID, &headExecutionID, &unresolvedExecutionID, &unresolvedReason); err != nil {
		return fmt.Errorf("read target active head: %w", err)
	}
	if err := validateUnresolvedTargetState(unresolvedExecutionID, unresolvedReason); err != nil {
		return err
	}
	if err := validateTargetHead(headVersion, headMigrationID, headExecutionID); err != nil {
		return err
	}
	if len(events) == 0 {
		if headVersion != 0 || headMigrationID != "" || headExecutionID != "" || len(existing) != 0 {
			return ErrImportConflict
		}
	} else {
		last := events[len(events)-1]
		if headVersion == 0 && len(existing) != 0 || headVersion != 0 && (headVersion != last.row.Version || headMigrationID != fmt.Sprint(last.migrationID) || headExecutionID != last.executionID || len(existing) != len(events)) {
			return ErrImportConflict
		}
	}
	for _, event := range events {
		if _, exists := existing[event.executionID]; exists {
			continue
		}
		at := event.row.ExecutedAt.UTC()
		if _, err := target.ExecContext(ctx, `INSERT INTO if3110_platform.execution_commits(execution_id,phase,batch_no,attempt_id,executed_sql,affected_rows,cursor_after,actor_id,committed_at) VALUES($1,'NORMAL',0,$2,$3,0,'',$4,$5)`, event.executionID, fmt.Sprintf("legacy-attempt-%d", event.row.ID), event.row.SQLText, event.actorID, at); err != nil {
			return fmt.Errorf("write legacy commit proof: %w", err)
		}
		if _, err := target.ExecContext(ctx, `INSERT INTO if3110_platform.migration_history_v2(execution_id,job_id,request_id,migration_id,revision_id,version,direction,mode,executed_sql,plan_checksum,actor_id,head_before,head_after,reverts_execution_id,committed_at) VALUES($1,$2,$3,$4,$5,$6,'APPLY','NORMAL',$7,$8,$9,$10,$1,'',$11)`, event.executionID, event.jobID, event.requestID, fmt.Sprint(event.migrationID), event.revisionID, event.row.Version, event.row.SQLText, event.planChecksum, event.actorID, event.headBefore, at); err != nil {
			return fmt.Errorf("write legacy baseline history: %w", err)
		}
	}
	for _, event := range events {
		if err := verifyImportedProof(ctx, target, event); err != nil {
			return err
		}
	}
	var proofCount int
	if err := target.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.execution_commits`).Scan(&proofCount); err != nil {
		return fmt.Errorf("count target commit proofs: %w", err)
	}
	if proofCount != len(events) {
		return ErrImportConflict
	}
	if len(events) > 0 && headVersion == 0 {
		last := events[len(events)-1]
		if _, err := target.ExecContext(ctx, `UPDATE if3110_platform.database_migration_state SET active_head_migration_id=$1,active_head_execution_id=$2,active_head_version=$3,updated_at=NOW() WHERE singleton_id=1`, fmt.Sprint(last.migrationID), last.executionID, last.row.Version); err != nil {
			return fmt.Errorf("set imported active head: %w", err)
		}
	}
	return nil
}

func validateUnresolvedTargetState(executionID, reason string) error {
	if executionID != "" || reason != "" {
		return ErrImportConflict
	}
	return nil
}

type stateQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validateEmptyM2Target(ctx context.Context, q stateQueryer) error {
	var historyCount, proofCount, headVersion int64
	var migrationID, executionID, unresolvedExecutionID, unresolvedReason string
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.migration_history_v2`).Scan(&historyCount); err != nil {
		return fmt.Errorf("inspect existing M2 history: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM if3110_platform.execution_commits`).Scan(&proofCount); err != nil {
		return fmt.Errorf("inspect existing M2 commit proofs: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT active_head_version,active_head_migration_id,active_head_execution_id,unresolved_execution_id,unresolved_reason FROM if3110_platform.database_migration_state WHERE singleton_id=1`).Scan(&headVersion, &migrationID, &executionID, &unresolvedExecutionID, &unresolvedReason); err != nil {
		return fmt.Errorf("inspect existing M2 target state: %w", err)
	}
	return validateFreshTargetState(historyCount, proofCount, headVersion, migrationID, executionID, unresolvedExecutionID, unresolvedReason)
}

func validateEmptyM2TargetIfPresent(ctx context.Context, q stateQueryer) error {
	historyExists, err := inspectM2TableSet(ctx, q)
	if err != nil {
		return err
	}
	if !historyExists {
		return nil
	}
	return validateEmptyM2Target(ctx, q)
}

func ensureLegacyTargetM2Schema(ctx context.Context, target *sql.Tx) error {
	historyExists, err := inspectM2TableSet(ctx, target)
	if err != nil {
		return err
	}
	if historyExists {
		return nil
	}
	if err := execution.EnsureTargetSchemaV2OnExecer(ctx, target); err != nil {
		return fmt.Errorf("ensure target M2 schema: %w", err)
	}
	return nil
}

func inspectM2TableSet(ctx context.Context, q stateQueryer) (bool, error) {
	var historyExists, proofsExist, stateExists bool
	if err := q.QueryRowContext(ctx, `SELECT to_regclass('if3110_platform.migration_history_v2') IS NOT NULL,to_regclass('if3110_platform.execution_commits') IS NOT NULL,to_regclass('if3110_platform.database_migration_state') IS NOT NULL`).Scan(&historyExists, &proofsExist, &stateExists); err != nil {
		return false, fmt.Errorf("inspect M2 target metadata: %w", err)
	}
	if err := validateM2TableSet(historyExists, proofsExist, stateExists); err != nil {
		return false, err
	}
	return historyExists, nil
}

func validateM2TableSet(historyExists, proofsExist, stateExists bool) error {
	if historyExists != proofsExist || historyExists != stateExists {
		return ErrImportConflict
	}
	return nil
}

func preflightFirstImport(ctx context.Context, platformDB *sql.DB, target *sql.Tx, databaseID contracts.DatabaseID) error {
	var mappingCount int
	if err := platformDB.QueryRowContext(ctx, `SELECT count(*) FROM legacy_migration_map WHERE database_id=$1`, databaseID).Scan(&mappingCount); err != nil {
		return fmt.Errorf("check existing legacy mappings: %w", err)
	}
	if mappingCount > 0 {
		return nil
	}
	return validateEmptyM2TargetIfPresent(ctx, target)
}

func validateFreshTargetState(historyCount, proofCount, headVersion int64, migrationID, executionID, unresolvedExecutionID, unresolvedReason string) error {
	if historyCount != 0 || proofCount != 0 || headVersion != 0 || migrationID != "" || executionID != "" || unresolvedExecutionID != "" || unresolvedReason != "" {
		return ErrImportConflict
	}
	return nil
}

func validateTargetHead(version int64, migrationID, executionID string) error {
	if version == 0 && (migrationID != "" || executionID != "") || version > 0 && (migrationID == "" || executionID == "") {
		return ErrImportConflict
	}
	return nil
}

type existingEvent struct {
	jobID, requestID, migrationID, revisionID, direction, sql, checksum, actorID, headBefore, headAfter string
	version                                                                                             int64
	committedAt                                                                                         time.Time
}

type importedProof struct {
	phase        string
	attemptID    string
	executedSQL  string
	affectedRows int64
	cursorAfter  string
	actorID      string
	batchNo      int
	committedAt  time.Time
}

func verifyImportedProof(ctx context.Context, tx *sql.Tx, event importedEvent) error {
	rows, err := tx.QueryContext(ctx, `SELECT phase,batch_no,attempt_id,executed_sql,affected_rows,cursor_after,actor_id,committed_at FROM if3110_platform.execution_commits WHERE execution_id=$1`, event.executionID)
	if err != nil {
		return fmt.Errorf("read imported commit proof: %w", err)
	}
	defer rows.Close()
	var found bool
	for rows.Next() {
		var proof importedProof
		if err := rows.Scan(&proof.phase, &proof.batchNo, &proof.attemptID, &proof.executedSQL, &proof.affectedRows, &proof.cursorAfter, &proof.actorID, &proof.committedAt); err != nil {
			return fmt.Errorf("scan imported commit proof: %w", err)
		}
		if found || !matchesImportedProof(proof, event) {
			return ErrImportConflict
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate imported commit proofs: %w", err)
	}
	if !found {
		return ErrImportConflict
	}
	return nil
}

func matchesImportedProof(proof importedProof, event importedEvent) bool {
	return proof.phase == "NORMAL" && proof.batchNo == 0 && proof.attemptID == fmt.Sprintf("legacy-attempt-%d", event.row.ID) &&
		proof.executedSQL == event.row.SQLText && proof.affectedRows == 0 && proof.cursorAfter == "" && proof.actorID == event.actorID &&
		event.row.ExecutedAt != nil && proof.committedAt.Equal(event.row.ExecutedAt.UTC())
}

func readExistingLegacyEvents(ctx context.Context, tx *sql.Tx) (map[string]existingEvent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT execution_id,job_id,request_id,migration_id,revision_id,version,direction,executed_sql,plan_checksum,actor_id,head_before,head_after,committed_at FROM if3110_platform.migration_history_v2`)
	if err != nil {
		return nil, fmt.Errorf("read target M2 history before import: %w", err)
	}
	defer rows.Close()
	result := make(map[string]existingEvent)
	for rows.Next() {
		var id string
		var event existingEvent
		if err := rows.Scan(&id, &event.jobID, &event.requestID, &event.migrationID, &event.revisionID, &event.version, &event.direction, &event.sql, &event.checksum, &event.actorID, &event.headBefore, &event.headAfter, &event.committedAt); err != nil {
			return nil, fmt.Errorf("scan target M2 history: %w", err)
		}
		result[id] = event
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate target M2 history: %w", err)
	}
	return result, nil
}

func sameImportedEvent(existing existingEvent, want importedEvent) bool {
	return existing.jobID == want.jobID && existing.requestID == want.requestID && existing.migrationID == fmt.Sprint(want.migrationID) && existing.revisionID == want.revisionID &&
		existing.version == want.row.Version && existing.direction == "APPLY" && existing.sql == want.row.SQLText &&
		existing.checksum == want.planChecksum && existing.actorID == want.actorID && existing.headBefore == want.headBefore &&
		existing.headAfter == want.executionID && existing.committedAt.Equal(want.row.ExecutedAt.UTC())
}
