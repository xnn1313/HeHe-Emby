-- 0016: batch-0 foundation, PostgreSQL twin of the SQLite migration.
-- activity_events unified event log; scheduler_runs progress/cancel.
CREATE TABLE IF NOT EXISTS activity_events (
    id BIGSERIAL PRIMARY KEY,
    type TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'info',
    actor TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_activity_type_time ON activity_events(type, created_at);
CREATE INDEX IF NOT EXISTS idx_activity_time ON activity_events(created_at);
ALTER TABLE scheduler_runs ADD COLUMN progress INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scheduler_runs ADD COLUMN cancel_requested INTEGER NOT NULL DEFAULT 0;
