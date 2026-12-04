-- migration 118: workspace schedules
--
-- The twin of internal/state/migrations/0118_workspace_schedules.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_schedules (
    id text PRIMARY KEY NOT NULL,
    owner text NOT NULL,
    organisation text NOT NULL,
    owner_id bigint NOT NULL CHECK (owner_id > 0),
    organisation_id bigint NOT NULL CHECK (organisation_id > 0),
    repository text NOT NULL,
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    name text NOT NULL,
    ref text NOT NULL DEFAULT '',
    golden_id text NOT NULL DEFAULT '',
    prompt text NOT NULL,
    agent text NOT NULL,
    permission_mode text NOT NULL,
    time_limit_s bigint NOT NULL CHECK (time_limit_s > 0),
    end_policy text NOT NULL,
    keep_hours bigint NOT NULL DEFAULT 0 CHECK (keep_hours >= 0),
    rule_interval bigint NOT NULL CHECK (rule_interval BETWEEN 1 AND 12),
    rule_unit text NOT NULL,
    rule_days bigint NOT NULL DEFAULT 0 CHECK (rule_days BETWEEN 0 AND 127),
    rule_position text NOT NULL DEFAULT '',
    rule_kind text NOT NULL DEFAULT '',
    rule_at bigint NOT NULL CHECK (rule_at BETWEEN 0 AND 1439),
    anchor text NOT NULL,
    timezone text NOT NULL,
    next_slot text NOT NULL DEFAULT '',
    paused_at text NOT NULL DEFAULT '',
    deleted_at text NOT NULL DEFAULT '',
    created_by text NOT NULL,
    created_at text NOT NULL,
    updated_at text NOT NULL,
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0)
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_schedules_name_idx ON workspace_schedules(owner_id, name)
    WHERE deleted_at = '';
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedules_due_idx ON workspace_schedules(next_slot)
    WHERE deleted_at = '' AND paused_at = '';
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_schedule_runs (
    id text PRIMARY KEY NOT NULL,
    schedule_id text NOT NULL,
    owner_id bigint NOT NULL CHECK (owner_id > 0),
    slot text NOT NULL,
    manual bigint NOT NULL DEFAULT 0 CHECK (manual IN (0, 1)),
    admitted bigint NOT NULL DEFAULT 0 CHECK (admitted IN (0, 1)),
    state text NOT NULL,
    outcome text NOT NULL DEFAULT '',
    reason text NOT NULL DEFAULT '',
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    time_limit_s bigint NOT NULL CHECK (time_limit_s > 0),
    end_policy text NOT NULL,
    keep_hours bigint NOT NULL DEFAULT 0 CHECK (keep_hours >= 0),
    start_by text NOT NULL,
    workspace_id text NOT NULL DEFAULT '',
    compute_id text NOT NULL DEFAULT '',
    workspace_name text NOT NULL DEFAULT '',
    renamed bigint NOT NULL DEFAULT 0 CHECK (renamed IN (0, 1)),
    conversation text NOT NULL DEFAULT '',
    launched_at text NOT NULL DEFAULT '',
    started_at text NOT NULL DEFAULT '',
    ended_at text NOT NULL DEFAULT '',
    agent_state text NOT NULL DEFAULT '',
    agent_event text NOT NULL DEFAULT '',
    agent_at text NOT NULL DEFAULT '',
    agent_seen_at text NOT NULL DEFAULT '',
    branch text NOT NULL DEFAULT '',
    branch_pushed text NOT NULL DEFAULT '',
    pr_number bigint NOT NULL DEFAULT 0 CHECK (pr_number >= 0),
    pr_url text NOT NULL DEFAULT '',
    removal text NOT NULL DEFAULT '',
    remove_after text NOT NULL DEFAULT '',
    removal_detail text NOT NULL DEFAULT '',
    suspension text NOT NULL DEFAULT '',
    created_at text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_schedule_runs_slot_idx ON workspace_schedule_runs(schedule_id, slot)
    WHERE manual = 0;
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_schedule_idx ON workspace_schedule_runs(schedule_id, created_at);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_owner_idx ON workspace_schedule_runs(owner_id, created_at);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_open_idx ON workspace_schedule_runs(state)
    WHERE state <> 'ended';
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_removal_idx ON workspace_schedule_runs(remove_after)
    WHERE remove_after <> '';
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_suspension_idx ON workspace_schedule_runs(created_at, id)
    WHERE suspension IN ('due', 'requested', 'refused');
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_tasks (
    workspace_id text PRIMARY KEY NOT NULL,
    prompt text NOT NULL,
    permission_mode text NOT NULL,
    created_at text NOT NULL
);
-- +billet:end
