-- name: PurgeDeliveredText :execrows
-- Safety net: text of delivered chapters and finished jobs must be gone.
UPDATE sentences s SET text = NULL
FROM chapters c
WHERE s.job_id = c.job_id AND s.chapter = c.idx
  AND s.text IS NOT NULL AND c.status = 'delivered';

-- name: PurgeCancelledText :execrows
UPDATE sentences s SET text = NULL
FROM jobs j
WHERE s.job_id = j.id AND s.text IS NOT NULL AND j.status = 'cancelled';

-- name: DeleteJobsBefore :execrows
-- Old jobs whose work is over (done, cancelled, or abandoned while open).
DELETE FROM jobs WHERE updated_at < $1 AND status IN ('done', 'cancelled', 'open');
