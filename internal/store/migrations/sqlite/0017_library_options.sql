-- 0017: batch-2 library options. options_json holds the per-library
-- LibraryOptions document ('' = all defaults, zero-rescan upgrade);
-- manual_cover marks an uploaded cover that generation must not
-- overwrite; scan_runs is the per-library scan history (the legacy
-- scans table stays for scan-status compatibility). Additive only.
ALTER TABLE libraries ADD COLUMN options_json TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN manual_cover INTEGER NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS scan_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    library_id INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    finished_at INTEGER NOT NULL DEFAULT 0,
    added INTEGER NOT NULL DEFAULT 0,
    updated INTEGER NOT NULL DEFAULT 0,
    deleted INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'running'
);
CREATE INDEX IF NOT EXISTS idx_scan_runs_library ON scan_runs(library_id, id DESC);
