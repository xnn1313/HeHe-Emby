-- 0020: batch-5 console + notifications + task triggers. Additive.
CREATE TABLE IF NOT EXISTS webhooks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL DEFAULT '',
    format TEXT NOT NULL DEFAULT 'json',
    headers_json TEXT NOT NULL DEFAULT '{}',
    events_json TEXT NOT NULL DEFAULT '[]',
    group_by_series INTEGER NOT NULL DEFAULT 0,
    proxy TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL DEFAULT 0,
    last_status INTEGER NOT NULL DEFAULT 0,
    last_sent_at INTEGER NOT NULL DEFAULT 0,
    sent_count INTEGER NOT NULL DEFAULT 0,
    fail_count INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS notify_switches (
    channel TEXT NOT NULL,
    event TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel, event)
);
CREATE TABLE IF NOT EXISTS metrics_samples (
    ts INTEGER PRIMARY KEY,
    rss_mb INTEGER NOT NULL DEFAULT 0,
    heap_mb INTEGER NOT NULL DEFAULT 0,
    goroutines INTEGER NOT NULL DEFAULT 0
);
ALTER TABLE login_failures ADD COLUMN client TEXT NOT NULL DEFAULT '';
ALTER TABLE login_failures ADD COLUMN device TEXT NOT NULL DEFAULT '';
ALTER TABLE login_failures ADD COLUMN reason TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduler_tasks ADD COLUMN triggers_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE scheduler_tasks ADD COLUMN options_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE scheduler_tasks ADD COLUMN category TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduler_tasks ADD COLUMN origin TEXT NOT NULL DEFAULT 'user';
ALTER TABLE scheduler_runs ADD COLUMN trigger_kind TEXT NOT NULL DEFAULT '';
-- Seeded default tasks become builtin (not deletable, only disable).
UPDATE scheduler_tasks SET origin = 'builtin' WHERE name IN ('定时扫库（全部）', '定时备份', '数据库优化');
-- Legacy activity types fold into the batch-5 registry names.
UPDATE activity_events SET type = 'auth.login_failed' WHERE type = 'auth.failed';
UPDATE activity_events SET type = 'user.updated' WHERE type IN ('user.disabled', 'user.policy_changed');
