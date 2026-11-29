-- maestro_agents schema v2: artifact content in a host's blob backend
-- (ADR 0028). Expand-only: one column and one constraint on artifacts, two
-- new tables.

-- An artifact's content is in exactly one place: the row (content) or the
-- blob backend (blob_key, the object the store wrote). Every v1 row has
-- content, so the constraint holds on existing data.
ALTER TABLE maestro_agents.artifacts ADD COLUMN blob_key text COLLATE "C" UNIQUE;
ALTER TABLE maestro_agents.artifacts ADD CONSTRAINT artifacts_one_home
    CHECK ((content IS NULL) <> (blob_key IS NULL));

-- An upload's pin: proof that the instance holds the digest's content,
-- which a commit linking it with an uploaded put_artifact requires, and
-- the object holding it (blob_key; NULL when the content was already
-- stored and the upload only proved possession). A pin older than the
-- sweep's grace period is removed.
CREATE TABLE maestro_agents.artifact_pins (
    digest    text COLLATE "C" NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    instance  text COLLATE "C" NOT NULL,
    blob_key  text COLLATE "C" UNIQUE,
    size      bigint NOT NULL CHECK (size >= 0),
    pinned_at timestamptz NOT NULL,
    PRIMARY KEY (digest, instance)
);
CREATE INDEX artifact_pins_pinned_at ON maestro_agents.artifact_pins (pinned_at);

-- A sweep's intent to delete an object nothing names, recorded before the
-- delete is sent, so an upload never pins an object a delete still in
-- flight may remove. Removed once the delete is confirmed.
CREATE TABLE maestro_agents.blob_tombstones (
    blob_key text COLLATE "C" PRIMARY KEY,
    digest   text COLLATE "C" NOT NULL,
    at       timestamptz NOT NULL
);

INSERT INTO maestro_agents.schema_version (version) VALUES (2);
