-- name: CheckpointExists :one
SELECT EXISTS (SELECT 1 FROM maestro_agents.checkpoints WHERE instance = $1 AND seq = $2);

-- name: GetCheckpoint :one
SELECT * FROM maestro_agents.checkpoints WHERE instance = $1 AND seq = $2;

-- name: LatestCheckpoint :one
SELECT * FROM maestro_agents.checkpoints WHERE instance = $1 ORDER BY seq DESC LIMIT 1;

-- name: InsertCheckpoint :exec
INSERT INTO maestro_agents.checkpoints (instance, seq, scope_kind, scope_id, state, record_seq, format)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: EntryAt :one
SELECT at FROM maestro_agents.entries WHERE run = $1 AND seq = $2;

-- name: InsertEntry :exec
INSERT INTO maestro_agents.entries (run, seq, step, kind, payload, at)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListEntries :many
SELECT * FROM maestro_agents.entries WHERE run = $1 AND seq > $2 ORDER BY seq;

-- name: InsertEvent :exec
INSERT INTO maestro_agents.events (run, seq, at, kind, payload) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT DO NOTHING;

-- name: ListEvents :many
SELECT * FROM maestro_agents.events WHERE run = $1 AND seq > $2 ORDER BY seq;
