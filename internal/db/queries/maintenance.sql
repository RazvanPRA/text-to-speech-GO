-- name: PurgeDeliveredText :execrows
-- Safety net: text of acked chapters (delivered, or failed and acked) must be gone.
UPDATE sentences s SET text = NULL
FROM chapters c
WHERE s.job_id = c.job_id AND s.chapter = c.idx
  AND s.text IS NOT NULL AND (c.status = 'delivered' OR c.delivered_at IS NOT NULL);

-- name: PurgeCancelledText :execrows
UPDATE sentences s SET text = NULL
FROM jobs j
WHERE s.job_id = j.id AND s.text IS NOT NULL AND j.status = 'cancelled';

-- name: DeleteJobsBefore :execrows
-- Idle jobs whose work is over: done, cancelled, or abandoned while open.
-- A job with a chapter still pending, under synthesis or waiting for the
-- phone's ack is never deleted, however old.
DELETE FROM jobs j
WHERE j.updated_at < $1
  AND j.status IN ('done', 'cancelled', 'open')
  AND (j.status <> 'done' OR NOT EXISTS (
        SELECT 1 FROM chapters c
        WHERE c.job_id = j.id AND (c.status IN ('pending', 'synth', 'ready')
                                   OR (c.status = 'failed' AND c.delivered_at IS NULL))));

-- name: ExpireQueuedJobs :one
-- A queued job with no progress for the whole retention (its model was
-- removed, it can never run) is cancelled and loses its text.
WITH expired AS (
    UPDATE jobs SET status = 'cancelled', updated_at = now()
    WHERE status = 'queued' AND updated_at < $1
    RETURNING id
), purged AS (
    UPDATE sentences s
    SET status = CASE WHEN s.status IN ('pending', 'synth') THEN 'cancelled' ELSE s.status END,
        text = NULL
    FROM expired e WHERE s.job_id = e.id
    RETURNING 1
)
SELECT (SELECT count(*) FROM expired)::bigint AS jobs, (SELECT count(*) FROM purged)::bigint AS sentences;

-- name: PurgeStaleReadyText :execrows
-- A ready chapter never acked within the retention (the phone is gone) keeps
-- its audio for a late ack, but not its text.
UPDATE sentences s SET text = NULL
FROM chapters c
WHERE s.job_id = c.job_id AND s.chapter = c.idx
  AND s.text IS NOT NULL AND c.status = 'ready' AND c.ready_at < $1;
