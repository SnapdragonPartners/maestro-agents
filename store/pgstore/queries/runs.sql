-- name: GetRun :one
SELECT * FROM maestro_agents.runs WHERE id = $1;

-- name: RunForTrigger :one
SELECT * FROM maestro_agents.runs WHERE instance = $1 AND trigger_id = $2;

-- name: ActiveRun :one
SELECT * FROM maestro_agents.runs
WHERE instance = $1 AND status IN ('runnable', 'waiting');

-- name: InsertRun :execrows
INSERT INTO maestro_agents.runs (
    id, instance, agent_type, agent_version, trigger_id, trigger_kind, status,
    reason_code, reason_budget, trigger, consumed, version, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, 'runnable', '', '', $7, $8, 1, $9, $9)
ON CONFLICT DO NOTHING;

-- name: UpdateRun :exec
UPDATE maestro_agents.runs
SET status = $2, reason_code = $3, reason_budget = $4, consumed = $5, version = $6, updated_at = $7
WHERE id = $1;

-- name: RunsOldest :many
SELECT * FROM maestro_agents.runs
WHERE instance = sqlc.arg(instance)
  AND (NOT sqlc.arg(has_after)::boolean OR (created_at, id) > (sqlc.arg(after_created)::timestamptz, sqlc.arg(after_id)::text))
  AND (sqlc.arg(statuses)::text = '' OR status = ANY (string_to_array(sqlc.arg(statuses)::text, ',')))
ORDER BY created_at, id
LIMIT sqlc.arg(page_limit);

-- name: RunsNewest :many
SELECT * FROM maestro_agents.runs
WHERE instance = sqlc.arg(instance)
  AND (NOT sqlc.arg(has_after)::boolean OR (created_at, id) < (sqlc.arg(after_created)::timestamptz, sqlc.arg(after_id)::text))
  AND (sqlc.arg(statuses)::text = '' OR status = ANY (string_to_array(sqlc.arg(statuses)::text, ',')))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: GetCancel :one
SELECT run, cause, requested_at FROM maestro_agents.cancel_requests WHERE run = $1;

-- name: InsertCancel :exec
INSERT INTO maestro_agents.cancel_requests (run, cause, requested_at) VALUES ($1, $2, $3);
