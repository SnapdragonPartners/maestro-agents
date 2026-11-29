-- name: EnsureObject :exec
INSERT INTO maestro_agents.objects (namespace, key, version, deleted) VALUES ($1, $2, 0, true)
ON CONFLICT DO NOTHING;

-- name: LockObject :one
SELECT version, deleted FROM maestro_agents.objects WHERE namespace = $1 AND key = $2 FOR UPDATE;

-- name: PutObject :exec
UPDATE maestro_agents.objects SET version = $3, deleted = false, json = $4, bytes = $5
WHERE namespace = $1 AND key = $2;

-- name: DeleteObject :exec
UPDATE maestro_agents.objects SET version = $3, deleted = true, json = NULL, bytes = NULL
WHERE namespace = $1 AND key = $2;

-- name: GetObject :one
SELECT * FROM maestro_agents.objects WHERE namespace = $1 AND key = $2;

-- name: ListObjects :many
SELECT key, version FROM maestro_agents.objects
WHERE namespace = $1 AND NOT deleted
  AND substring(convert_to(key, 'UTF8') FROM 1 FOR octet_length(sqlc.arg(prefix)::bytea)) = sqlc.arg(prefix)::bytea
ORDER BY key;
