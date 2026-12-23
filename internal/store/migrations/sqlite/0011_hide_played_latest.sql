-- 0011: per-user Configuration.HidePlayedInLatest (Nova alignment).
-- Default 1 matches Nova's observed default (Latest hides played).
ALTER TABLE users ADD COLUMN hide_played_in_latest INTEGER NOT NULL DEFAULT 1;
