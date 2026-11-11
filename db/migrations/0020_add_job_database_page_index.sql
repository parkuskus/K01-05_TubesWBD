CREATE INDEX IF NOT EXISTS jobs_database_page_idx
    ON jobs (database_id, created_at DESC, id DESC);
