CREATE TABLE legacy_migration_map (
    database_id BIGINT NOT NULL REFERENCES database_connections(id) ON DELETE RESTRICT,
    legacy_row_id BIGINT NOT NULL CHECK (legacy_row_id > 0),
    legacy_version BIGINT NOT NULL CHECK (legacy_version > 0),
    legacy_status TEXT NOT NULL CHECK (legacy_status IN ('DRAFT', 'APPLIED', 'FAILED')),
    source_checksum TEXT NOT NULL CHECK (source_checksum ~ '^[0-9a-f]{64}$'),
    migration_id BIGINT NOT NULL REFERENCES migration_definitions(id) ON DELETE RESTRICT,
    legacy_execution_id TEXT NOT NULL UNIQUE,
    import_state TEXT NOT NULL CHECK (import_state IN ('PREPARED', 'IMPORTED')),
    legacy_created_by TEXT NOT NULL DEFAULT '',
    legacy_executed_by TEXT NOT NULL DEFAULT '',
    legacy_error_message TEXT NOT NULL DEFAULT '',
    legacy_created_at TIMESTAMPTZ,
    legacy_updated_at TIMESTAMPTZ,
    legacy_executed_at TIMESTAMPTZ,
    imported_at TIMESTAMPTZ,
    PRIMARY KEY (database_id, legacy_row_id),
    UNIQUE (database_id, legacy_version)
);
