CREATE TABLE IF NOT EXISTS chart_cache (
 source TEXT NOT NULL, media_type TEXT NOT NULL DEFAULT '',
 entries_json TEXT NOT NULL DEFAULT '[]', fetched_at INTEGER NOT NULL DEFAULT 0,
 failures INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (source, media_type));
