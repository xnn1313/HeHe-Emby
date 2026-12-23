-- 0016: batch-0 foundation. activity_events is the unified event log
-- (Nova-style type names, e.g. auth.failed, library.scan_completed);
-- scheduler_runs gains progress/cancel for the task registry.
-- Additive only.
CREATE TABLE IF NOT EXISTS activity_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    type TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'info',
    actor TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_activity_type_time ON activity_events(type, created_at);
CREATE INDEX IF NOT EXISTS idx_activity_time ON activity_events(created_at);
ALTER TABLE scheduler_runs ADD COLUMN progress INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scheduler_runs ADD COLUMN cancel_requested INTEGER NOT NULL DEFAULT 0;
