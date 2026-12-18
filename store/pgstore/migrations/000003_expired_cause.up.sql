-- maestro_agents schema v3 (ADR 0034, item 7): a cancel request may give the
-- cause 'expired', a request's deadline having passed. Expand-only: the
-- check on the cause is replaced by one that admits the four causes.
ALTER TABLE maestro_agents.cancel_requests DROP CONSTRAINT cancel_requests_cause_check;
ALTER TABLE maestro_agents.cancel_requests ADD CONSTRAINT cancel_requests_cause_check
    CHECK (cause IN ('operator', 'superseded', 'unauthorized', 'expired'));

INSERT INTO maestro_agents.schema_version (version) VALUES (3);
