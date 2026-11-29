-- name: ListTriggers :many
SELECT * FROM maestro_agents.triggers WHERE instance = $1 ORDER BY seq;

-- name: GetTrigger :one
SELECT * FROM maestro_agents.triggers WHERE instance = $1 AND id = $2;

-- name: MaxTriggerSeq :one
SELECT coalesce(max(seq), 0)::bigint FROM maestro_agents.triggers WHERE instance = $1;

-- name: InsertTrigger :exec
INSERT INTO maestro_agents.triggers (instance, id, seq, kind, payload, enqueued_at)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: DeleteTrigger :exec
DELETE FROM maestro_agents.triggers WHERE instance = $1 AND id = $2;
