-- name: InsertArtifact :exec
INSERT INTO maestro_agents.artifacts (digest, media_type, size, content) VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING;

-- name: InsertLink :exec
INSERT INTO maestro_agents.artifact_links (instance, digest) VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: LinkedArtifact :one
SELECT a.digest, a.media_type, a.size, a.content
FROM maestro_agents.artifact_links l
JOIN maestro_agents.artifacts a ON a.digest = l.digest
WHERE l.instance = $1 AND l.digest = $2;
