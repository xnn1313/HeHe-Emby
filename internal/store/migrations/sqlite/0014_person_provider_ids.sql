-- 0014: person external IDs (batch 5a).
-- people gains imdb_id plus provider_ids (JSON object with lowercase
-- provider keys, e.g. {"imdb":"nm0000206","tmdb":"11"}); tmdb_id /
-- imdb_id stay as synced, indexable columns for the two hot providers.
-- The UNIQUE constraint on name is dropped: identity is the external
-- ID, so two different people who share a name (different TMDB/IMDb
-- ids) must be able to coexist. SQLite cannot drop a column UNIQUE
-- in place, so the table is rebuilt. item_people rows are backed up
-- first because DROP TABLE people cascades into them (foreign_keys
-- is on and cannot be disabled inside the migration transaction);
-- ids are preserved, so the links restore verbatim against the new
-- table. The whole migration is one transaction.
CREATE TABLE people_new_0014 (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    tmdb_id TEXT NOT NULL DEFAULT '',
    image_path TEXT NOT NULL DEFAULT '',
    hidden INTEGER NOT NULL DEFAULT 0,
    imdb_id TEXT NOT NULL DEFAULT '',
    provider_ids TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO people_new_0014(id, name, tmdb_id, image_path, hidden, imdb_id, provider_ids)
    SELECT id, name, tmdb_id, image_path, hidden, '',
        CASE WHEN tmdb_id <> '' THEN json_object('tmdb', tmdb_id) ELSE '{}' END
    FROM people;
CREATE TABLE item_people_backup_0014 AS SELECT * FROM item_people;
DROP TABLE people;
ALTER TABLE people_new_0014 RENAME TO people;
INSERT INTO item_people SELECT * FROM item_people_backup_0014;
DROP TABLE item_people_backup_0014;
CREATE INDEX IF NOT EXISTS idx_people_name ON people(name);
CREATE INDEX IF NOT EXISTS idx_people_tmdb_id ON people(tmdb_id);
CREATE INDEX IF NOT EXISTS idx_people_imdb_id ON people(imdb_id);
