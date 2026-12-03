-- +goose Up
-- Eviction must skip audio still referenced by an undelivered chapter.
CREATE INDEX sentences_cache_key_idx ON sentences (cache_key) WHERE cache_key IS NOT NULL;

-- +goose Down
DROP INDEX sentences_cache_key_idx;
