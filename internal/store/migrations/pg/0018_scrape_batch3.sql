-- 0018: batch-3 scrape, PostgreSQL twin of the SQLite migration.
-- usage_counts (provider+day), probe_failures, items.ratings_updated_at.
-- Additive only.
CREATE TABLE IF NOT EXISTS usage_counts (
    provider TEXT NOT NULL,
    day TEXT NOT NULL,
    count BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (provider, day)
);
CREATE TABLE IF NOT EXISTS probe_failures (
    id BIGSERIAL PRIMARY KEY,
    file_id BIGINT NOT NULL UNIQUE,
    item_id BIGINT NOT NULL DEFAULT 0,
    path TEXT NOT NULL DEFAULT '',
    is_strm BIGINT NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    attempts BIGINT NOT NULL DEFAULT 1,
    last_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_probe_failures_last ON probe_failures(last_at DESC);
ALTER TABLE items ADD COLUMN ratings_updated_at BIGINT NOT NULL DEFAULT 0;
