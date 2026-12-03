-- name: CreateDevice :one
INSERT INTO devices (name, token_hash) VALUES ($1, $2)
RETURNING *;

-- name: DeviceByTokenHash :one
SELECT * FROM devices WHERE token_hash = $1;

-- name: TouchDevice :execrows
UPDATE devices SET last_seen_at = now() WHERE id = $1;

-- name: ListDevices :many
SELECT * FROM devices ORDER BY created_at;

-- name: DeleteDevice :execrows
DELETE FROM devices WHERE id = $1;
