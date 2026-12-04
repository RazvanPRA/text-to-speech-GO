-- +goose Up
-- S5 queue: a failed attempt waits until not_before before it is retried.
ALTER TABLE sentences ADD COLUMN not_before timestamptz;

-- Workers claim by model among queued jobs.
CREATE INDEX jobs_queued_model_idx ON jobs (model, priority, created_at) WHERE status = 'queued';

-- Restart recovery looks for claims left behind by a crash.
CREATE INDEX sentences_synth_idx ON sentences (job_id, chapter) WHERE status = 'synth';

-- +goose Down
DROP INDEX sentences_synth_idx;
DROP INDEX jobs_queued_model_idx;
ALTER TABLE sentences DROP COLUMN not_before;
