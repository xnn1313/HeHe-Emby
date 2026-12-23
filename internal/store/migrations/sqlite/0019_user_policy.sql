-- 0019: batch-4 user Policy/Configuration. Additive only.
-- Reused existing columns (no duplicates): is_admin, disabled,
-- max_concurrent (=SimultaneousStreamLimit), enable_all_folders +
-- user_libraries (=EnabledFolders), enable_media_playback,
-- enable_content_downloading, enable_content_deletion,
-- upload_limit_mbps (semantics extended: -1 follow global, 0
-- unlimited, >0 Mbps cap), hide_played_in_latest
-- (=Configuration.HidePlayedInLatest).
ALTER TABLE users ADD COLUMN is_hidden INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN avatar_path TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN avatar_tag TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN upload_burst_mb INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN device_whitelist_json TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN delete_library_ids TEXT NOT NULL DEFAULT '[]';
ALTER TABLE users ADD COLUMN remote_bitrate_limit_bps INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN enable_remote_access INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_user_preference_access INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_subtitle_downloading INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN enable_subtitle_management INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN policy_extra_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE users ADD COLUMN configuration_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE users ADD COLUMN last_login_at INTEGER NOT NULL DEFAULT 0;

-- Seed the Emby remote bitrate limit from the pre-batch-4 upload cap
-- so the Policy projection keeps its old value; afterwards the two
-- are independent (0 = unlimited).
UPDATE users SET remote_bitrate_limit_bps = upload_limit_mbps * 1000000 WHERE upload_limit_mbps > 0;
