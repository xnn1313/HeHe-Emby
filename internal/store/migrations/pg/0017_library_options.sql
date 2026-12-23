-- 0017: batch-2 library options, PostgreSQL twin of the SQLite
-- migration. options_json '' = all defaults; manual_cover marks an
-- uploaded cover; scan_runs is the per-library scan history.
ALTER TABLE libraries ADD COLUMN options_json TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN manual_cover BIGINT NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS scan_runs (
    id BIGSERIAL PRIMARY KEY,
    library_id BIGINT NOT NULL,
    started_at BIGINT NOT NULL DEFAULT 0,
    finished_at BIGINT NOT NULL DEFAULT 0,
    added INTEGER NOT NULL DEFAULT 0,
    updated INTEGER NOT NULL DEFAULT 0,
    deleted INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'running'
);
CREATE INDEX IF NOT EXISTS idx_scan_runs_library ON scan_runs(library_id, id DESC);
