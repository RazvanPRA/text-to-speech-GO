-- +goose Up
-- S7 pairing: `abook-voice pair` stores one short-lived code, hashed; the
-- phone exchanges it once for a device token (POST /v1/pair). Only one
-- pairing exists at a time: creating one deletes the others.
CREATE TABLE pairings (
    id         text        PRIMARY KEY DEFAULT gen_random_uuid()::text,
    code_hash  bytea       NOT NULL CHECK (length(code_hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    failures   integer     NOT NULL DEFAULT 0,
    -- set when the code was used; the device's removal drops the row.
    device_id  text        REFERENCES devices (id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE pairings;
