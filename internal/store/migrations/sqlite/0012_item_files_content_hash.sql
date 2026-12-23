-- 0012: scan staleness fingerprint for item_files (batch 4b).
-- .strm files store a hash of their content (a refreshed 115 direct
-- link often keeps the same size/mtime); other files store the sibling
-- -mediainfo.json size+mtime so a changed sidecar triggers a re-read.
ALTER TABLE item_files ADD COLUMN content_hash TEXT NOT NULL DEFAULT '';
