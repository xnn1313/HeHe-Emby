-- 0015: batch-5 follow-up (小八对照). Items gain provider_ids (JSON
-- object, lowercase keys) so unknown NFO uniqueid providers (tvdb,
-- anidb, ...) round-trip instead of being dropped; tmdb_id / imdb_id /
-- douban_id stay as synced columns. People gain birth/death/place so
-- the Person DTO can carry PremiereDate/EndDate/ProductionLocations.
-- Additive only: existing rows keep working with no rescan (zero-rescan
-- in-place upgrade); provider_ids is backfilled from the hot columns.
ALTER TABLE items ADD COLUMN provider_ids TEXT NOT NULL DEFAULT '{}';
UPDATE items SET provider_ids = json_object('tmdb', tmdb_id) WHERE tmdb_id <> '' AND imdb_id = '' AND douban_id = '';
UPDATE items SET provider_ids = json_object('imdb', lower(imdb_id)) WHERE tmdb_id = '' AND imdb_id <> '' AND douban_id = '';
UPDATE items SET provider_ids = json_object('douban', douban_id) WHERE tmdb_id = '' AND imdb_id = '' AND douban_id <> '';
UPDATE items SET provider_ids = json_object('tmdb', tmdb_id, 'imdb', lower(imdb_id)) WHERE tmdb_id <> '' AND imdb_id <> '' AND douban_id = '';
UPDATE items SET provider_ids = json_object('tmdb', tmdb_id, 'douban', douban_id) WHERE tmdb_id <> '' AND imdb_id = '' AND douban_id <> '';
UPDATE items SET provider_ids = json_object('imdb', lower(imdb_id), 'douban', douban_id) WHERE tmdb_id = '' AND imdb_id <> '' AND douban_id <> '';
UPDATE items SET provider_ids = json_object('tmdb', tmdb_id, 'imdb', lower(imdb_id), 'douban', douban_id) WHERE tmdb_id <> '' AND imdb_id <> '' AND douban_id <> '';
ALTER TABLE people ADD COLUMN birthday TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN deathday TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN place_of_birth TEXT NOT NULL DEFAULT '';
-- Person favorites live apart from user_data (whose item_id FK points
-- at items); merge transfers them so a favorite survives dedupe.
CREATE TABLE IF NOT EXISTS person_user_data (
    user_id INTEGER NOT NULL,
    person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
    favorite INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(user_id, person_id)
);
