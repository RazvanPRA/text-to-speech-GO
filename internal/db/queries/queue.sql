-- The S5 work queue. A worker claims one sentence at a time in a short
-- transaction (SKIP LOCKED), synthesizes outside any transaction, then
-- completes, retries, fails or releases the claim. Every one of those is
-- fenced on (status = 'synth', attempts = the claim's attempt), so a claim
-- that was cancelled, recovered or claimed again changes nothing.

-- name: ClaimNext :one
-- The best pending sentence of a queued job of one model: the lowest
-- effective priority (a chapter boost overrides the job's), then the oldest
-- job, then reading order. Two steps keep it cheap on a 30k-sentence job:
-- rank the few chapters that have claimable work, then take the lowest
-- unlocked pending sentence of the first one that has one (the nested loop
-- stops at the first hit, so only that sentence is locked).
WITH best AS (
    SELECT c.job_id, c.idx,
           row_number() OVER (ORDER BY coalesce(c.boost, j.priority), j.created_at, c.job_id, c.idx) AS rank
    FROM chapters c
    JOIN jobs j ON j.id = c.job_id
    WHERE j.status = 'queued' AND j.model = sqlc.arg(model)::text
      AND c.status IN ('pending', 'synth')
      AND EXISTS (
          SELECT 1 FROM sentences p
          WHERE p.job_id = c.job_id AND p.chapter = c.idx AND p.status = 'pending'
            AND (p.not_before IS NULL OR p.not_before <= now()))
    ORDER BY rank
    LIMIT 16
),
next AS (
    SELECT n.job_id, n.chapter, n.idx
    FROM best b
    CROSS JOIN LATERAL (
        SELECT s.job_id, s.chapter, s.idx FROM sentences s
        WHERE s.job_id = b.job_id AND s.chapter = b.idx AND s.status = 'pending'
          AND (s.not_before IS NULL OR s.not_before <= now())
        ORDER BY s.idx
        LIMIT 1
        FOR UPDATE SKIP LOCKED
    ) n
    ORDER BY b.rank
    LIMIT 1
)
UPDATE sentences s
SET status = 'synth', claimed_at = now(), attempts = s.attempts + 1, not_before = NULL
FROM next, jobs j
WHERE s.job_id = next.job_id AND s.chapter = next.chapter AND s.idx = next.idx AND j.id = s.job_id
RETURNING s.job_id, s.chapter, s.idx, s.attempts, s.text, s.text_sha1, j.model, j.voice, j.lang;


-- name: CompleteClaimed :execrows
UPDATE sentences
SET status = 'done', cache_key = sqlc.arg(cache_key), duration_ms = sqlc.arg(duration_ms),
    error_code = NULL, claimed_at = NULL
WHERE job_id = sqlc.arg(job_id) AND chapter = sqlc.arg(chapter) AND idx = sqlc.arg(idx)
  AND status = 'synth' AND attempts = sqlc.arg(attempt);

-- name: RetryClaimed :execrows
UPDATE sentences
SET status = 'pending', not_before = sqlc.arg(not_before), error_code = sqlc.arg(error_code), claimed_at = NULL
WHERE job_id = sqlc.arg(job_id) AND chapter = sqlc.arg(chapter) AND idx = sqlc.arg(idx)
  AND status = 'synth' AND attempts = sqlc.arg(attempt);

-- name: FailClaimed :execrows
-- A sentence that will never be synthesized loses its text at once.
UPDATE sentences
SET status = 'failed', error_code = sqlc.arg(error_code), text = NULL, claimed_at = NULL
WHERE job_id = sqlc.arg(job_id) AND chapter = sqlc.arg(chapter) AND idx = sqlc.arg(idx)
  AND status = 'synth' AND attempts = sqlc.arg(attempt);

-- name: ReleaseClaimed :execrows
-- Graceful shutdown: the attempt did not happen.
UPDATE sentences
SET status = 'pending', attempts = attempts - 1, claimed_at = NULL
WHERE job_id = sqlc.arg(job_id) AND chapter = sqlc.arg(chapter) AND idx = sqlc.arg(idx)
  AND status = 'synth' AND attempts = sqlc.arg(attempt);

-- name: FailOrphanClaims :many
-- Restart recovery, part 1: a claim left by a crash that has used all its
-- attempts is failed (a sentence that crashes the process cannot loop).
UPDATE sentences
SET status = 'failed', error_code = 'crashed', text = NULL, claimed_at = NULL
WHERE status = 'synth' AND attempts >= sqlc.arg(max_attempts)::integer
RETURNING job_id, chapter;

-- name: RequeueOrphanClaims :execrows
-- Restart recovery, part 2: every other claim goes back to pending.
UPDATE sentences SET status = 'pending', claimed_at = NULL WHERE status = 'synth';

-- name: ChapterWork :one
SELECT count(*) FILTER (WHERE status IN ('pending', 'synth'))::integer AS open,
       count(*) FILTER (WHERE status = 'done')::integer AS done
FROM sentences WHERE job_id = $1 AND chapter = $2;

-- name: JobHasOpenWork :one
SELECT EXISTS (SELECT 1 FROM sentences WHERE job_id = $1 AND status IN ('pending', 'synth'));

-- name: SettleChapter :execrows
-- A chapter with no work left: ready (to push), or failed when no sentence
-- of it could be synthesized.
UPDATE chapters SET status = sqlc.arg(status), ready_at = now()
WHERE job_id = sqlc.arg(job_id) AND idx = sqlc.arg(idx) AND status IN ('pending', 'synth');

-- name: SettleEmptyChapters :exec
UPDATE chapters SET status = 'ready', ready_at = now()
WHERE job_id = $1 AND sentence_count = 0 AND status = 'pending';

-- name: GetChapter :one
SELECT * FROM chapters WHERE job_id = $1 AND idx = $2;

-- name: BoostChapter :execrows
UPDATE chapters SET boost = sqlc.arg(boost) WHERE job_id = sqlc.arg(job_id) AND idx = sqlc.arg(idx);

-- name: NotifyQueue :exec
-- Wakes the workers (db.QueueChannel); delivered when the transaction commits.
SELECT pg_notify('abv_queue', '');
