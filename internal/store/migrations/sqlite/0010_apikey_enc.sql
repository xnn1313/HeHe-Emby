-- 0010: encrypted API-key secret so admin GET /emby/Auth/Keys can
-- return plaintext like Nova/Emby. Pre-existing keys have no enc copy
-- and list without AccessToken (rotate to get one).
ALTER TABLE api_keys ADD COLUMN key_enc TEXT NOT NULL DEFAULT '';
