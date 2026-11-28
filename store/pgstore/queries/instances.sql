-- name: EnsureInstance :exec
INSERT INTO maestro_agents.instances (instance) VALUES ($1)
ON CONFLICT DO NOTHING;

-- name: LockInstance :one
SELECT owner, epoch, lease_expiry FROM maestro_agents.instances
WHERE instance = $1 FOR UPDATE;

-- name: GetInstance :one
SELECT owner, epoch, lease_expiry FROM maestro_agents.instances
WHERE instance = $1;

-- name: SetOwner :exec
UPDATE maestro_agents.instances SET owner = $2, epoch = $3, lease_expiry = $4
WHERE instance = $1;

-- name: Claimable :many
SELECT r.instance, r.id FROM maestro_agents.runs r
LEFT JOIN maestro_agents.instances i ON i.instance = r.instance
WHERE r.status = 'runnable'
  AND (i.instance IS NULL OR i.owner = '' OR i.lease_expiry IS NULL OR i.lease_expiry <= sqlc.arg(now)::timestamptz)
ORDER BY r.instance;

-- name: Clock :one
SELECT clock_timestamp()::timestamptz;
