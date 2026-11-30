-- Reverts maestro_agents schema v2. Destructive for a store with a blob
-- backend: artifacts whose content is in the backend are removed with
-- their links (v1 cannot name their content), and so are pins and
-- tombstones; the objects themselves stay in the backend.
DELETE FROM maestro_agents.artifact_links l
    USING maestro_agents.artifacts a
    WHERE a.digest = l.digest AND a.blob_key IS NOT NULL;
DELETE FROM maestro_agents.artifacts WHERE blob_key IS NOT NULL;
DROP TABLE maestro_agents.blob_tombstones;
DROP TABLE maestro_agents.artifact_pins;
ALTER TABLE maestro_agents.artifacts DROP CONSTRAINT artifacts_one_home;
ALTER TABLE maestro_agents.artifacts DROP COLUMN blob_key;
DELETE FROM maestro_agents.schema_version WHERE version = 2;
