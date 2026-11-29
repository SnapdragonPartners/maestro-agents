-- maestro_agents schema v1 (ADR 0027): the records store.Store and
-- store.Telemetry fix, and nothing else (ADR 0024, item 8). Apply with
-- your migration tool before deploying a release that requires it; the
-- package never runs DDL. Requires PostgreSQL 13+ in a UTF8 database.
--
-- Identifiers are text COLLATE "C", so every ordering is byte order. Raw
-- JSON is json, not jsonb: json keeps the input text exactly. Byte values
-- are bytea, NULL distinct from empty.

CREATE SCHEMA IF NOT EXISTS maestro_agents;

-- An instance's ownership record. Its row is the instance's lock: every
-- write to the instance's records takes it FOR UPDATE first.
CREATE TABLE maestro_agents.instances (
    instance     text COLLATE "C" PRIMARY KEY,
    owner        text COLLATE "C" NOT NULL DEFAULT '',
    epoch        bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    lease_expiry timestamptz
);

CREATE TABLE maestro_agents.runs (
    id            text COLLATE "C" PRIMARY KEY,
    instance      text COLLATE "C" NOT NULL,
    agent_type    text COLLATE "C" NOT NULL,
    agent_version text COLLATE "C" NOT NULL,
    trigger_id    text COLLATE "C" NOT NULL,
    trigger_kind  text COLLATE "C" NOT NULL,
    status        text COLLATE "C" NOT NULL
        CHECK (status IN ('runnable', 'waiting', 'succeeded', 'failed', 'cancelled')),
    reason_code   text COLLATE "C" NOT NULL,
    reason_budget text COLLATE "C" NOT NULL,
    trigger       json,
    consumed      json,
    version       bigint NOT NULL CHECK (version >= 1),
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    UNIQUE (instance, trigger_id)
);

-- At most one non-terminal run per instance (ADR 0003, item 2): a backstop
-- to the instance lock.
CREATE UNIQUE INDEX runs_one_active_idx ON maestro_agents.runs (instance)
    WHERE status IN ('runnable', 'waiting');
CREATE INDEX runs_instance_created_idx ON maestro_agents.runs (instance, created_at, id);
CREATE INDEX runs_runnable_idx ON maestro_agents.runs (instance) WHERE status = 'runnable';

CREATE TABLE maestro_agents.cancel_requests (
    run          text COLLATE "C" PRIMARY KEY REFERENCES maestro_agents.runs (id),
    cause        text COLLATE "C" NOT NULL CHECK (cause IN ('operator', 'superseded', 'unauthorized')),
    requested_at timestamptz NOT NULL
);

CREATE TABLE maestro_agents.triggers (
    instance    text COLLATE "C" NOT NULL,
    id          text COLLATE "C" NOT NULL,
    seq         bigint NOT NULL CHECK (seq >= 1),
    kind        text COLLATE "C" NOT NULL,
    payload     json,
    enqueued_at timestamptz NOT NULL,
    PRIMARY KEY (instance, id),
    UNIQUE (instance, seq)
);

CREATE TABLE maestro_agents.checkpoints (
    instance   text COLLATE "C" NOT NULL,
    seq        bigint NOT NULL CHECK (seq >= 1),
    scope_kind text COLLATE "C" NOT NULL,
    scope_id   text COLLATE "C" NOT NULL,
    state      json,
    record_seq bigint NOT NULL CHECK (record_seq >= 0),
    format     bigint NOT NULL,
    PRIMARY KEY (instance, seq)
);

CREATE TABLE maestro_agents.entries (
    run     text COLLATE "C" NOT NULL REFERENCES maestro_agents.runs (id),
    seq     bigint NOT NULL CHECK (seq >= 1),
    step    bigint NOT NULL CHECK (step >= 0),
    kind    text COLLATE "C" NOT NULL,
    payload json,
    at      timestamptz NOT NULL,
    PRIMARY KEY (run, seq)
);

-- Artifact content is stored once per digest. It is NULL only for a
-- store with a blob backend (a later schema version); this one always
-- writes it.
CREATE TABLE maestro_agents.artifacts (
    digest     text COLLATE "C" PRIMARY KEY CHECK (digest ~ '^[0-9a-f]{64}$'),
    media_type text COLLATE "C" NOT NULL,
    size       bigint NOT NULL CHECK (size >= 0),
    content    bytea
);

-- An artifact's links: the instances that may read it (ADR 0024, item 9).
CREATE TABLE maestro_agents.artifact_links (
    instance text COLLATE "C" NOT NULL,
    digest   text COLLATE "C" NOT NULL REFERENCES maestro_agents.artifacts (digest),
    PRIMARY KEY (instance, digest)
);

-- Objects, shared by namespace. A deletion leaves a tombstone row, so a
-- key's versions never repeat.
CREATE TABLE maestro_agents.objects (
    namespace text COLLATE "C" NOT NULL,
    key       text COLLATE "C" NOT NULL,
    version   bigint NOT NULL CHECK (version >= 0),
    deleted   boolean NOT NULL,
    json      json,
    bytes     bytea,
    PRIMARY KEY (namespace, key),
    CHECK (deleted OR ((json IS NULL) <> (bytes IS NULL)))
);

-- Telemetry events (store.Telemetry): observations, never state.
CREATE TABLE maestro_agents.events (
    run     text COLLATE "C" NOT NULL,
    seq     bigint NOT NULL CHECK (seq >= 1),
    at      timestamptz NOT NULL,
    kind    text COLLATE "C" NOT NULL,
    payload json,
    PRIMARY KEY (run, seq)
);

CREATE TABLE maestro_agents.schema_version (
    version    integer PRIMARY KEY,
    applied_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO maestro_agents.schema_version (version) VALUES (1);
