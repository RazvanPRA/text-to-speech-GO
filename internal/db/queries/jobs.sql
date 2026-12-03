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
SELECT * FROM jobs WHERE device_id = $1 ORDER BY created_at;

-- name: ListChapters :many
SELECT * FROM chapters WHERE job_id = $1 ORDER BY idx;

-- name: MarkChapterReady :execrows
UPDATE chapters SET status = 'ready', ready_at = now()
WHERE job_id = $1 AND idx = $2 AND status IN ('pending', 'synth');

-- name: MarkChapterDelivered :execrows
UPDATE chapters SET status = 'delivered', delivered_at = now()
WHERE job_id = $1 AND idx = $2 AND status = 'ready';

-- name: PurgeChapterText :exec
UPDATE sentences SET text = NULL
WHERE job_id = $1 AND chapter = $2 AND text IS NOT NULL;

-- name: ChapterTexts :many
-- For tests and the scheduler: sentences with their (possibly purged) text.
SELECT idx, text_sha1, text, status FROM sentences
WHERE job_id = $1 AND chapter = $2 ORDER BY idx;
