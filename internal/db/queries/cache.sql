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

-- name: EvictionCandidates :many
-- Least recently used entries to drop so the total fits max_bytes. Audio
-- referenced by a chapter that is not delivered yet is pinned: it is never
-- a candidate, but its bytes still count against the cap.
WITH pinned AS (
    SELECT a.key, a.bytes FROM audio_cache a
    WHERE EXISTS (
        SELECT 1 FROM sentences s
        JOIN chapters c ON c.job_id = s.job_id AND c.idx = s.chapter
        WHERE s.cache_key = a.key AND c.status <> 'delivered'
    )
),
ranked AS (
    SELECT a.*, sum(a.bytes) OVER (ORDER BY a.last_used_at DESC, a.key) AS running
    FROM audio_cache a
    WHERE a.key NOT IN (SELECT key FROM pinned)
)
SELECT r.key, r.path, r.bytes, r.sample_rate, r.duration_ms, r.format, r.created_at, r.last_used_at
FROM ranked r
WHERE (SELECT coalesce(sum(bytes), 0) FROM pinned) + r.running > sqlc.arg(max_bytes)::bigint
ORDER BY r.last_used_at, r.key;

-- name: DeleteCacheEntry :execrows
-- First phase of eviction (the purger removes the file next, under the same
-- key lock as audiostore.Put). Skipped if the entry was used again or became
-- referenced in between.
DELETE FROM audio_cache a
WHERE a.key = sqlc.arg(key) AND a.last_used_at = sqlc.arg(last_used_at)
  AND NOT EXISTS (
    SELECT 1 FROM sentences s
    JOIN chapters c ON c.job_id = s.job_id AND c.idx = s.chapter
    WHERE s.cache_key = a.key AND c.status <> 'delivered'
  );
