-- 0007: API key scope. Existing keys default to 'admin' (their historical
-- behavior); new keys may be created 'readonly'.
ALTER TABLE api_keys ADD COLUMN scope TEXT NOT NULL DEFAULT 'admin';
