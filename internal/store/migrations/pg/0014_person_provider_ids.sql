-- 0014: person external IDs (batch 5a), PostgreSQL twin of the SQLite
-- migration. people gains imdb_id plus provider_ids (JSON object text
-- with lowercase provider keys, e.g. {"imdb": "nm0000206", "tmdb": "11"});
-- tmdb_id / imdb_id stay as synced, indexable columns. The UNIQUE
-- constraint on name is dropped: identity is the external ID, so two
-- different people who share a name must be able to coexist.
ALTER TABLE people DROP CONSTRAINT IF EXISTS people_name_key;
ALTER TABLE people ADD COLUMN imdb_id TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN provider_ids TEXT NOT NULL DEFAULT '{}';
UPDATE people SET provider_ids = jsonb_build_object('tmdb', tmdb_id)::text WHERE tmdb_id <> '';
CREATE INDEX IF NOT EXISTS idx_people_name ON people(name);
CREATE INDEX IF NOT EXISTS idx_people_tmdb_id ON people(tmdb_id);
CREATE INDEX IF NOT EXISTS idx_people_imdb_id ON people(imdb_id);
