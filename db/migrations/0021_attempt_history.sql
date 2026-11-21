-- Audit records are independent of operational jobs and target transactions.
-- Existing executed_sql values sometimes contained planned, unexecuted SQL.
-- Keep that legacy value separately; never promote it to an executed snapshot.
ALTER TABLE job_attempts ADD COLUMN audit_snapshot JSONB NOT NULL DEFAULT '{}';
ALTER TABLE job_attempts ADD COLUMN sql_capture_version INT NOT NULL DEFAULT 0;
ALTER TABLE job_attempts ALTER COLUMN sql_capture_version SET DEFAULT 1;

UPDATE job_attempts a SET audit_snapshot = jsonb_build_object(
    'database_id', j.database_id, 'request_id', j.request_id, 'actor_id', j.actor_id,
    'direction', j.direction, 'mode', j.mode, 'plan', j.plan_payload
) FROM jobs j WHERE j.id = a.job_id;

CREATE FUNCTION snapshot_attempt_plan() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT jsonb_build_object(
        'database_id', j.database_id, 'request_id', j.request_id, 'actor_id', j.actor_id,
        'direction', j.direction, 'mode', j.mode, 'plan', j.plan_payload
    ) INTO NEW.audit_snapshot FROM jobs j WHERE j.id = NEW.job_id;
    RETURN NEW;
END $$;
CREATE TRIGGER snapshot_attempt_plan BEFORE INSERT ON job_attempts
    FOR EACH ROW EXECUTE FUNCTION snapshot_attempt_plan();

-- Written outside the target transaction at the dispatch boundary. A dispatch
-- proves a client attempt, not server acceptance or commit (especially on crash).
CREATE TABLE migration_attempt_sql (
    id BIGSERIAL PRIMARY KEY,
    attempt_id TEXT NOT NULL,
    query TEXT NOT NULL,
    parameters JSONB NOT NULL DEFAULT '[]',
    dispatched_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX migration_attempt_sql_attempt_idx ON migration_attempt_sql(attempt_id, id);

CREATE TABLE migration_attempt_history (
    attempt_id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL,
    execution_id TEXT NOT NULL,
    database_id TEXT NOT NULL,
    attempt_no INT NOT NULL,
    snapshot JSONB NOT NULL,
    status TEXT NOT NULL,
    attempt_status TEXT NOT NULL,
    executed_sql TEXT NOT NULL,
    statements JSONB NOT NULL,
    sql_capture TEXT NOT NULL,
    legacy_sql TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ NOT NULL,
    reverts_execution_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX migration_attempt_history_timeline_idx
    ON migration_attempt_history(database_id, finished_at, ('attempt:' || attempt_id));
CREATE INDEX migration_attempt_history_success_idx
    ON migration_attempt_history(database_id, execution_id) WHERE status = 'SUCCESS';
CREATE INDEX migration_attempt_history_reverts_idx
    ON migration_attempt_history(database_id, reverts_execution_id) WHERE status = 'SUCCESS';
CREATE INDEX migration_attempt_history_job_idx ON migration_attempt_history(job_id);

CREATE FUNCTION append_attempt_history(a job_attempts) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    outcome TEXT;
    queries TEXT;
    captured JSONB;
BEGIN
    IF a.finished_at IS NULL THEN RETURN; END IF;
    SELECT CASE
        WHEN a.error_code = 'LEASE_EXPIRED' THEN 'UNKNOWN'
        WHEN a.sql_capture_version = 0 AND a.status = 'COMMITTED' THEN 'UNKNOWN'
        WHEN a.status = 'COMMITTED' THEN CASE WHEN j.status IN ('PARTIAL', 'PARTIALLY_REVERTED') THEN j.status ELSE 'SUCCESS' END
        WHEN a.status = 'UNKNOWN' THEN 'UNKNOWN'
        WHEN j.status IN ('PARTIAL', 'PARTIALLY_REVERTED', 'BLOCKED') THEN j.status
        ELSE 'FAILED' END INTO outcome FROM jobs j WHERE j.id = a.job_id;
    SELECT COALESCE(string_agg(s.query, E'\n\n' ORDER BY s.id), ''),
        COALESCE(jsonb_agg(jsonb_build_object('query', s.query, 'parameters', s.parameters,
            'dispatched_at', s.dispatched_at) ORDER BY s.id), '[]')
        INTO queries, captured FROM migration_attempt_sql s WHERE s.attempt_id = a.id;
    INSERT INTO migration_attempt_history (
        attempt_id, job_id, execution_id, database_id, attempt_no, snapshot, status,
        attempt_status, executed_sql, statements, sql_capture, legacy_sql, error_code,
        started_at, finished_at, reverts_execution_id
    ) VALUES (
        a.id, a.job_id,
        CASE WHEN a.audit_snapshot->>'direction' = 'RESUME'
             THEN COALESCE(NULLIF(a.audit_snapshot->'plan'->>'OriginExecutionID', ''), a.execution_id)
             ELSE a.execution_id END,
        a.audit_snapshot->>'database_id', a.attempt_no,
        a.audit_snapshot, outcome, a.status, queries, captured,
        CASE WHEN a.sql_capture_version = 0 THEN 'LEGACY_UNVERIFIED'
             WHEN queries <> '' THEN 'DISPATCHED'
             WHEN a.error_code = 'LEASE_EXPIRED' THEN 'UNKNOWN'
             ELSE 'NOT_EXECUTED' END,
        CASE WHEN a.sql_capture_version = 0 THEN a.executed_sql ELSE '' END,
        COALESCE(a.error_code, ''), a.started_at, a.finished_at,
        CASE WHEN outcome = 'SUCCESS' AND a.audit_snapshot->>'direction' IN ('ROLLBACK', 'COMPENSATE')
             THEN COALESCE(a.audit_snapshot->'plan'->>'OriginExecutionID', '') ELSE '' END
    );
END $$;

SELECT append_attempt_history(a) FROM job_attempts a WHERE a.finished_at IS NOT NULL;

CREATE FUNCTION finalize_attempt_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.finished_at IS NOT NULL AND (TG_OP = 'INSERT' OR OLD.finished_at IS NULL) THEN
        PERFORM append_attempt_history(NEW);
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER finalize_attempt_history AFTER INSERT OR UPDATE ON job_attempts
    FOR EACH ROW EXECUTE FUNCTION finalize_attempt_history();

CREATE FUNCTION reject_attempt_audit_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'migration attempt audit is immutable' USING ERRCODE = '55000';
END $$;
CREATE TRIGGER immutable_attempt_history BEFORE UPDATE OR DELETE ON migration_attempt_history
    FOR EACH ROW EXECUTE FUNCTION reject_attempt_audit_change();
CREATE TRIGGER immutable_attempt_sql BEFORE UPDATE OR DELETE ON migration_attempt_sql
    FOR EACH ROW EXECUTE FUNCTION reject_attempt_audit_change();

CREATE FUNCTION protect_attempt_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.audit_snapshot IS DISTINCT FROM OLD.audit_snapshot OR
       NEW.sql_capture_version IS DISTINCT FROM OLD.sql_capture_version THEN
        RAISE EXCEPTION 'attempt snapshot is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER protect_attempt_snapshot BEFORE UPDATE ON job_attempts
    FOR EACH ROW EXECUTE FUNCTION protect_attempt_snapshot();
