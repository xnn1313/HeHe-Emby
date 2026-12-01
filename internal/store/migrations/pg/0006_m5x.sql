-- 0006_m5x: user prefs, extra ratings, dynamic libraries, cover style, plugins
CREATE TABLE IF NOT EXISTS user_prefs (
    user_id BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    prefs TEXT NOT NULL DEFAULT '{}'
);
ALTER TABLE items ADD COLUMN douban_rating DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN mdblist_rating DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN douban_id TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN dynamic_rules TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN cover_style TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS plugins (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    version TEXT NOT NULL DEFAULT '',
    enabled BIGINT NOT NULL DEFAULT 0,
    manifest TEXT NOT NULL DEFAULT '{}',
    installed_at BIGINT NOT NULL DEFAULT 0
);
