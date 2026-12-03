-- +goose Up
-- Paired phones. The token is stored only as a SHA-256 hash.
CREATE TABLE devices (
    id           text        PRIMARY KEY DEFAULT gen_random_uuid()::text,
    name         text        NOT NULL,
    token_hash   bytea       NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz
);

-- Models the server has loaded (for /v1/models and diagnostics).
CREATE TABLE models_loaded (
    model_id    text        PRIMARY KEY,
    engine      text        NOT NULL,
    version     text        NOT NULL DEFAULT '',
    sample_rate integer     NOT NULL,
    voices      jsonb       NOT NULL DEFAULT '[]',
    loaded_at   timestamptz NOT NULL DEFAULT now()
);

-- One book (or part of one) in one voice, submitted by a phone.
-- priority: 0 = now, 1 = soon, 2 = prepare.
CREATE TABLE jobs (
    id            text        PRIMARY KEY,
    device_id     text        REFERENCES devices (id) ON DELETE CASCADE,
    book_id       text        NOT NULL,
    model         text        NOT NULL,
    voice         text        NOT NULL,
    lang          text        NOT NULL,
    priority      smallint    NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 2),
    status        text        NOT NULL DEFAULT 'open'
                  CHECK (status IN ('open', 'queued', 'done', 'cancelled')),
    chapter_count integer     NOT NULL DEFAULT 0 CHECK (chapter_count >= 0),
    total         integer     NOT NULL DEFAULT 0,
    done          integer     NOT NULL DEFAULT 0,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX jobs_device_idx ON jobs (device_id, created_at);
CREATE INDEX jobs_status_idx ON jobs (status) WHERE status IN ('open', 'queued');

-- Chapters are the unit of delivery: pushed when ready, acked by the phone.
CREATE TABLE chapters (
    job_id         text        NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    idx            integer     NOT NULL CHECK (idx >= 0),
    status         text        NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending', 'synth', 'ready', 'delivered', 'failed')),
    sentence_count integer     NOT NULL DEFAULT 0,
    done           integer     NOT NULL DEFAULT 0,
    bytes          bigint      NOT NULL DEFAULT 0,
    boost          smallint,   -- job.priority override for this chapter (0..2)
    ready_at       timestamptz,
    delivered_at   timestamptz,
    PRIMARY KEY (job_id, idx)
);

-- Sentences are the unit of synthesis. text is NULL once the chapter is
-- delivered (or the job cancelled): book text is never kept longer.
CREATE TABLE sentences (
    job_id      text        NOT NULL,
    chapter     integer     NOT NULL,
    idx         integer     NOT NULL CHECK (idx >= 0),
    text_sha1   bytea       NOT NULL CHECK (length(text_sha1) = 20),
    text        text,
    status      text        NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'synth', 'done', 'failed', 'cancelled')),
    cache_key   bytea,
    duration_ms integer,
    attempts    integer     NOT NULL DEFAULT 0,
    error_code  text,
    claimed_at  timestamptz,
    PRIMARY KEY (job_id, chapter, idx),
    FOREIGN KEY (job_id, chapter) REFERENCES chapters (job_id, idx) ON DELETE CASCADE
);
CREATE INDEX sentences_pending_idx ON sentences (job_id, chapter, idx) WHERE status = 'pending';

-- Content-addressed audio on the audio volume. key = sha256(model|voice|text).
CREATE TABLE audio_cache (
    key          bytea       PRIMARY KEY CHECK (length(key) = 32),
    path         text        NOT NULL,
    bytes        bigint      NOT NULL CHECK (bytes >= 0),
    sample_rate  integer     NOT NULL,
    duration_ms  integer     NOT NULL,
    format       text        NOT NULL CHECK (format IN ('pcm16', 'aac')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audio_cache_lru_idx ON audio_cache (last_used_at);

-- +goose Down
DROP TABLE audio_cache;
DROP TABLE sentences;
DROP TABLE chapters;
DROP TABLE jobs;
DROP TABLE models_loaded;
DROP TABLE devices;
