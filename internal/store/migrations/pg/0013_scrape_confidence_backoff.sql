-- 0013: scrape match confidence + unmatched backoff (batch 4c).
-- Low-confidence search matches are not auto-applied; the best candidate
-- is recorded for manual review (scrape_candidate_*) and the item stays
-- unmatched. scrape_attempts / scrape_next_retry_at persist the
-- exponential retry schedule so scheduled scrape runs skip items that
-- are not due yet; a manual rescrape overrides the schedule.
ALTER TABLE items ADD COLUMN scrape_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN scrape_next_retry_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN scrape_candidate_tmdb_id TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN scrape_candidate_name TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN scrape_candidate_score REAL NOT NULL DEFAULT 0;
