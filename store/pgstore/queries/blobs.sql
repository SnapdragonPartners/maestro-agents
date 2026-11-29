-- name: LockInstanceShared :one
SELECT owner, epoch FROM maestro_agents.instances
WHERE instance = $1 FOR SHARE;

-- name: GetPin :one
SELECT blob_key, size FROM maestro_agents.artifact_pins
WHERE digest = $1 AND instance = $2;

-- name: UpsertPin :exec
INSERT INTO maestro_agents.artifact_pins (digest, instance, blob_key, size, pinned_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (digest, instance) DO UPDATE
SET blob_key = EXCLUDED.blob_key, size = EXCLUDED.size, pinned_at = EXCLUDED.pinned_at;

-- name: DeletePin :exec
DELETE FROM maestro_agents.artifact_pins WHERE digest = $1 AND instance = $2;

-- name: StalePinDigests :many
SELECT DISTINCT digest FROM maestro_agents.artifact_pins
WHERE pinned_at < sqlc.arg(cutoff)::timestamptz AND digest > sqlc.arg(after)::text
ORDER BY digest
LIMIT sqlc.arg(page_size)::integer;

-- name: DeleteStalePins :execrows
DELETE FROM maestro_agents.artifact_pins
WHERE digest = $1 AND pinned_at < sqlc.arg(cutoff)::timestamptz;

-- name: BlobKeyNamed :one
SELECT EXISTS (
    SELECT 1 FROM maestro_agents.artifacts WHERE blob_key = sqlc.arg(blob_key)::text
    UNION ALL
    SELECT 1 FROM maestro_agents.artifact_pins WHERE blob_key = sqlc.arg(blob_key)::text
);

-- name: TombstoneExists :one
SELECT EXISTS (SELECT 1 FROM maestro_agents.blob_tombstones WHERE blob_key = $1);

-- name: InsertTombstone :exec
INSERT INTO maestro_agents.blob_tombstones (blob_key, digest, at) VALUES ($1, $2, $3)
ON CONFLICT DO NOTHING;

-- name: Tombstones :many
SELECT blob_key, digest FROM maestro_agents.blob_tombstones
WHERE blob_key > sqlc.arg(after)::text
ORDER BY blob_key
LIMIT sqlc.arg(page_size)::integer;

-- name: DeleteTombstone :exec
DELETE FROM maestro_agents.blob_tombstones WHERE blob_key = $1;
