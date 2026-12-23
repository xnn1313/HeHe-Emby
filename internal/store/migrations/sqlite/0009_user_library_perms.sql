-- 0009: per-user library permissions (batch 3). Defaults preserve
-- pre-batch3 behavior: all folders visible, playback/download allowed,
-- content deletion admin-only (enable_content_deletion defaults 0).
ALTER TABLE users ADD COLUMN enable_all_folders INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_media_playback INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_content_downloading INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_content_deletion INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN upload_limit_mbps INTEGER NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS user_libraries (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    library_id INTEGER NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    PRIMARY KEY(user_id, library_id)
);
