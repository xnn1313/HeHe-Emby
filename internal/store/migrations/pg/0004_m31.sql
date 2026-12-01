-- 0004_m31: lock flag, per-library scrape language, hidden people, markers
ALTER TABLE items ADD COLUMN locked BIGINT NOT NULL DEFAULT 0;
ALTER TABLE libraries ADD COLUMN scrape_language TEXT NOT NULL DEFAULT '';
ALTER TABLE people ADD COLUMN hidden BIGINT NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS item_markers (
    id BIGSERIAL PRIMARY KEY,
    item_id BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    start_ticks BIGINT NOT NULL DEFAULT 0,
    end_ticks BIGINT NOT NULL DEFAULT 0,
    UNIQUE(item_id, type)
);
