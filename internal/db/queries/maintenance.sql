-- name: PurgeDeliveredText :execrows
-- Safety net: text of delivered chapters must be gone.
UPDATE sentences s SET text = NULL
FROM chapters c
WHERE s.job_id = c.job_id AND s.chapter = c.idx
  AND s.text IS NOT NULL AND c.status = 'delivered';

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
        WHERE c.job_id = j.id AND c.status IN ('pending', 'synth', 'ready')));
