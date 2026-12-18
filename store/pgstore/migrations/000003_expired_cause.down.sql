-- Reverts maestro_agents schema v3. It refuses while any cancel request has
-- the cause 'expired', or any non-terminal run is a request closure (agent
-- type 'maestro-agents.request-closed'), which no v2 binary can finish:
-- dropping or rewriting them would lose what the record says happened (ADR
-- 0034, item 7). This guard protects the schema; it is not permission to
-- go back to older binaries (item 13).
DO $$
DECLARE
    expired bigint;
    closures bigint;
BEGIN
    SELECT count(*) INTO expired FROM maestro_agents.cancel_requests WHERE cause = 'expired';
    SELECT count(*) INTO closures FROM maestro_agents.runs
        WHERE agent_type = 'maestro-agents.request-closed' AND status IN ('runnable', 'waiting');
    IF expired > 0 OR closures > 0 THEN
        RAISE EXCEPTION 'maestro_agents v3 cannot be reverted: % cancel request(s) with cause expired and % unfinished request closure(s) remain (ADR 0034, item 7)', expired, closures;
    END IF;
END $$;

ALTER TABLE maestro_agents.cancel_requests DROP CONSTRAINT cancel_requests_cause_check;
ALTER TABLE maestro_agents.cancel_requests ADD CONSTRAINT cancel_requests_cause_check
    CHECK (cause IN ('operator', 'superseded', 'unauthorized'));
DELETE FROM maestro_agents.schema_version WHERE version = 3;
