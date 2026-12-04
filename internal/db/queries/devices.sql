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

-- name: DeviceByID :one
SELECT * FROM devices WHERE id = $1;

-- name: NotifyDevices :exec
-- Wakes every server's device listener (revocation). The channel name is
-- db.DevicesChannel; a test checks they agree.
SELECT pg_notify('abv_devices', '');

-- name: DeleteAllPairings :exec
DELETE FROM pairings;

-- name: InsertPairing :one
INSERT INTO pairings (code_hash, expires_at) VALUES ($1, $2)
RETURNING id;

-- name: LockLivePairing :one
-- The pairing a code can still redeem: unused, not expired, not burned.
SELECT * FROM pairings
WHERE device_id IS NULL AND expires_at > sqlc.arg(now)::timestamptz AND failures < sqlc.arg(max_failures)::integer
ORDER BY created_at DESC
LIMIT 1
FOR UPDATE;

-- name: CountPairingFailure :exec
UPDATE pairings SET failures = failures + 1 WHERE id = $1;

-- name: UsePairing :exec
UPDATE pairings SET device_id = $2 WHERE id = $1;

-- name: GetPairing :one
SELECT * FROM pairings WHERE id = $1;

-- name: DeletePairing :execrows
DELETE FROM pairings WHERE id = $1;
