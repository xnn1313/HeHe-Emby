-- 0005_m4: user concurrency limit, scheduler tasks + runs
ALTER TABLE users ADD COLUMN max_concurrent BIGINT NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS scheduler_tasks (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    library_id BIGINT NOT NULL DEFAULT 0,
    interval_minutes BIGINT NOT NULL DEFAULT 720,
    enabled BIGINT NOT NULL DEFAULT 1,
    last_run_at BIGINT NOT NULL DEFAULT 0,
    next_run_at BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS scheduler_runs (
    id BIGSERIAL PRIMARY KEY,
    task_id BIGINT NOT NULL REFERENCES scheduler_tasks(id) ON DELETE CASCADE,
    started_at BIGINT NOT NULL DEFAULT 0,
    finished_at BIGINT NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'running',
    message TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_scheduler_runs_task ON scheduler_runs(task_id, started_at);
