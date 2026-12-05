-- migration 123: schedule_run_agent_restarts
--
-- The twin of internal/state/migrations/0123_schedule_run_agent_restarts.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_restarts bigint NOT NULL DEFAULT 0 CHECK (agent_restarts >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_owner_starts bigint NOT NULL DEFAULT 0 CHECK (agent_owner_starts >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_owner_start_request text NOT NULL DEFAULT '';
-- +billet:end
