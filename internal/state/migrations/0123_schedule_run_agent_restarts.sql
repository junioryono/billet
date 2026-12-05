-- migration 123: schedule_run_agent_restarts
--
-- WHAT A SCHEDULED RUN'S RECORD SAYS OF ITS AGENT STARTED AGAIN (#1464). A run's agent its
-- guest's supervisor started again after a crash goes on with its task, told so in billet's
-- words, at most five times over the whole run; and its owner may start it again (#1462).
-- The run's record says both, so a run that finished after a restart, or one its owner
-- restarted by hand, reads that way, never as one that ran straight through.
--
-- agent_restarts is the most restarts its guest's supervisor was seen to count for the run's
-- agent, the guest's word: 0 is none seen. agent_owner_starts is how many of its owner's starts
-- of the agent the controller saw while the run was open, and agent_owner_start_request the
-- identity of the last one it counted, so a controller that takes over never counts one start
-- twice: '' is none.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_restarts INTEGER NOT NULL DEFAULT 0 CHECK (agent_restarts >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_owner_starts INTEGER NOT NULL DEFAULT 0 CHECK (agent_owner_starts >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN agent_owner_start_request TEXT NOT NULL DEFAULT ''
-- +billet:end
