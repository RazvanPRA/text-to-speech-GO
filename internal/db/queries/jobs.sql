-- name: InsertJob :one
-- Idempotent: a resubmitted job id returns no row (see GetJob).
INSERT INTO jobs (id, device_id, book_id, model, voice, lang, priority, chapter_count)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (id) DO NOTHING
RETURNING *;

-- name: GetJob :one
SELECT * FROM jobs WHERE id = $1;

-- name: LockJob :one
SELECT * FROM jobs WHERE id = $1 FOR UPDATE;

-- name: InsertChapter :exec
INSERT INTO chapters (job_id, idx) VALUES ($1, $2)
ON CONFLICT (job_id, idx) DO NOTHING;

-- name: InsertSentences :execrows
INSERT INTO sentences (job_id, chapter, idx, text_sha1, text)
SELECT sqlc.arg(job_id)::text, sqlc.arg(chapter)::integer,
       unnest(sqlc.arg(idxs)::integer[]),
       unnest(sqlc.arg(sha1s)::bytea[]),
       unnest(sqlc.arg(texts)::text[])
ON CONFLICT (job_id, chapter, idx) DO NOTHING;

-- name: RefreshChapterCount :exec
UPDATE chapters c
SET sentence_count = (SELECT count(*) FROM sentences s WHERE s.job_id = c.job_id AND s.chapter = c.idx)
WHERE c.job_id = $1 AND c.idx = $2;

-- name: CloseJob :one
UPDATE jobs
SET status = 'queued',
    total = (SELECT count(*) FROM sentences s WHERE s.job_id = jobs.id),
    updated_at = now()
WHERE id = $1 AND status = 'open'
RETURNING *;

-- name: CancelJob :execrows
UPDATE jobs SET status = 'cancelled', updated_at = now()
WHERE id = $1 AND status IN ('open', 'queued');

-- name: CancelJobSentences :exec
-- Unfinished sentences are cancelled; every sentence of the job loses its text.
UPDATE sentences
SET status = CASE WHEN status IN ('pending', 'synth') THEN 'cancelled' ELSE status END,
    text = NULL
WHERE job_id = $1;

-- name: ListJobsByDevice :many
-- A NULL device_id lists the jobs that are not bound to a device.
SELECT * FROM jobs WHERE device_id IS NOT DISTINCT FROM sqlc.narg(device_id) ORDER BY created_at;

-- name: ListChapters :many
SELECT * FROM chapters WHERE job_id = $1 ORDER BY idx;

-- name: MarkChapterReady :execrows
UPDATE chapters SET status = 'ready', ready_at = now()
WHERE job_id = $1 AND idx = $2 AND status IN ('pending', 'synth');

-- name: MarkChapterDelivered :execrows
-- The ack of a settled chapter. A failed chapter keeps its status.
UPDATE chapters
SET status = CASE WHEN status = 'ready' THEN 'delivered' ELSE status END, delivered_at = now()
WHERE job_id = $1 AND idx = $2 AND status IN ('ready', 'failed') AND delivered_at IS NULL;

-- name: PurgeChapterText :exec
UPDATE sentences SET text = NULL
WHERE job_id = $1 AND chapter = $2 AND text IS NOT NULL;

-- name: ChapterTexts :many
-- For tests and the scheduler: sentences with their (possibly purged) text.
SELECT idx, text_sha1, text, status, attempts, error_code FROM sentences
WHERE job_id = $1 AND chapter = $2 ORDER BY idx;

-- name: TouchJob :exec
-- Every chapter submission, transition and ack counts as activity.
UPDATE jobs SET updated_at = now() WHERE id = $1;

-- name: CompleteSentence :execrows
UPDATE sentences
SET status = 'done', cache_key = sqlc.arg(cache_key), duration_ms = sqlc.arg(duration_ms), error_code = NULL
WHERE job_id = sqlc.arg(job_id) AND chapter = sqlc.arg(chapter) AND idx = sqlc.arg(idx)
  AND status IN ('pending', 'synth');

-- name: BumpChapterDone :exec
UPDATE chapters
SET done = done + 1, status = CASE WHEN status = 'pending' THEN 'synth' ELSE status END
WHERE job_id = $1 AND idx = $2;

-- name: BumpJobDone :exec
UPDATE jobs SET done = done + 1, updated_at = now() WHERE id = $1;

-- name: FinishJob :execrows
UPDATE jobs SET status = 'done', updated_at = now() WHERE id = $1 AND status = 'queued';

-- name: ChapterAudio :many
-- What the hub pushes: every sentence of a chapter with its audio reference.
SELECT idx, text_sha1, status, error_code, cache_key, duration_ms FROM sentences
WHERE job_id = $1 AND chapter = $2 ORDER BY idx;

-- name: UndeliveredChapters :many
-- Settled chapters the device has not acked, in the order they settled.
-- Cancelled jobs push nothing more.
SELECT c.job_id, c.idx, c.status, c.sentence_count
FROM chapters c JOIN jobs j ON j.id = c.job_id
WHERE j.device_id = $1 AND j.status IN ('queued', 'done')
  AND c.status IN ('ready', 'failed') AND c.delivered_at IS NULL
ORDER BY c.ready_at, c.job_id, c.idx;

-- name: CountActiveJobs :one
SELECT count(*)::integer FROM jobs WHERE device_id = $1 AND status IN ('open', 'queued');

-- name: LockDevice :one
-- Serializes job creation per device, so the quota checks below cannot race.
SELECT id FROM devices WHERE id = $1 FOR UPDATE;

-- name: CountJobsLastHour :one
SELECT count(*)::integer FROM jobs WHERE device_id = $1 AND created_at > now() - interval '1 hour';
