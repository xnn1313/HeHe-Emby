-- 0018: batch-3 scrape. usage_counts is the provider+day external-call
-- counter (one row per provider per local day; cross-day reset is
-- inherent). probe_failures records ffprobe failures (local + STRM)
-- for the probe-failure list with retry/clear. items.ratings_updated_at
-- gates ratings refresh intervals. Additive only.
CREATE TABLE IF NOT EXISTS usage_counts (
    provider TEXT NOT NULL,
    day TEXT NOT NULL,
    count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (provider, day)
);
CREATE TABLE IF NOT EXISTS probe_failures (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id INTEGER NOT NULL UNIQUE,
    item_id INTEGER NOT NULL DEFAULT 0,
    path TEXT NOT NULL DEFAULT '',
    is_strm INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 1,
    last_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_probe_failures_last ON probe_failures(last_at DESC);
ALTER TABLE items ADD COLUMN ratings_updated_at INTEGER NOT NULL DEFAULT 0;
