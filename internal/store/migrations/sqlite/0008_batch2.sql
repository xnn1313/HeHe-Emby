-- 0008_batch2: original title search, device-bound sessions, display prefs
ALTER TABLE items ADD COLUMN original_name TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN token_enc TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_sessions_user_device ON sessions(user_id, device_id);
CREATE TABLE IF NOT EXISTS display_prefs (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    pref_id TEXT NOT NULL DEFAULT '',
    client TEXT NOT NULL DEFAULT '',
    data TEXT NOT NULL DEFAULT '{}',
    PRIMARY KEY(user_id, pref_id, client)
);
