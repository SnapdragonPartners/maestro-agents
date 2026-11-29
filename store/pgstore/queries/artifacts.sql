-- name: InsertArtifact :exec
INSERT INTO maestro_agents.artifacts (digest, media_type, size, content) VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING;

-- name: InsertBlobArtifact :exec
INSERT INTO maestro_agents.artifacts (digest, media_type, size, blob_key) VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING;

-- name: InsertLink :exec
INSERT INTO maestro_agents.artifact_links (instance, digest) VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: LinkedArtifact :one
SELECT a.digest, a.media_type, a.size, a.content, a.blob_key
FROM maestro_agents.artifact_links l
JOIN maestro_agents.artifacts a ON a.digest = l.digest
WHERE l.instance = $1 AND l.digest = $2;

-- name: ArtifactStored :one
SELECT EXISTS (SELECT 1 FROM maestro_agents.artifacts WHERE digest = $1);

-- name: LockDigest :exec
-- The per-digest lock (ADR 0028), held to the end of the transaction.
SELECT pg_advisory_xact_lock(sqlc.arg(key)::bigint);
