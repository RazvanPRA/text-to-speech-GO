-- name: TouchCache :one
UPDATE audio_cache SET last_used_at = now() WHERE key = $1
RETURNING *;

-- name: PutCache :exec
INSERT INTO audio_cache (key, path, bytes, sample_rate, duration_ms, format)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (key) DO UPDATE
SET path = EXCLUDED.path, bytes = EXCLUDED.bytes, sample_rate = EXCLUDED.sample_rate,
    duration_ms = EXCLUDED.duration_ms, format = EXCLUDED.format, last_used_at = now();

-- name: CacheTotalBytes :one
SELECT coalesce(sum(bytes), 0)::bigint AS total FROM audio_cache;

-- name: EvictCache :many
-- Removes the least recently used entries beyond max_bytes and returns them,
-- so the caller can delete the files.
WITH ranked AS (
    SELECT key, sum(bytes) OVER (ORDER BY last_used_at DESC, key) AS running
    FROM audio_cache
)
DELETE FROM audio_cache a
USING ranked r
WHERE a.key = r.key AND r.running > sqlc.arg(max_bytes)::bigint
RETURNING a.*;
