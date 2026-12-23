-- 0015: batch-5 follow-up (小八对照), PostgreSQL twin of the SQLite
-- migration. Items gain provider_ids (JSON object text, lowercase
-- keys) so unknown NFO uniqueid providers round-trip; people gain
-- birth/death/place for the Person DTO. Additive only, zero-rescan.
ALTER TABLE items ADD COLUMN provider_ids TEXT NOT NULL DEFAULT '{}';
UPDATE items SET provider_ids = jsonb_strip_nulls(jsonb_build_object(
    'tmdb', NULLIF(tmdb_id, ''),
    'imdb', NULLIF(lower(imdb_id), ''),
    'douban', NULLIF(douban_id, '')))::text
    WHERE tmdb_id <> '' OR imdb_id <> '' OR douban_id <> '';
ALTER TABLE people ADD COLUMN birthday TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN deathday TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN place_of_birth TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS person_user_data (
    user_id BIGINT NOT NULL,
    person_id BIGINT NOT NULL REFERENCES people(id) ON DELETE CASCADE,
    favorite INTEGER NOT NULL DEFAULT 0,
    updated_at BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(user_id, person_id)
);
