CREATE INDEX IF NOT EXISTS job_attempts_timeline_idx
    ON job_attempts (started_at, ('attempt:' || id))
    INCLUDE (job_id);
