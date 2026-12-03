-- migration 117: workspace_schedules
--
-- SCHEDULED WORKSPACES (#1321). A schedule records its owner's request, made in advance,
-- to open a workspace of a repository at a ref and start its coding agent on a prompt, at
-- each slot of a rule, and to end the workspace by a policy when the run ends.
--
-- workspace_schedules is the schedule: whose it is (owner_id, organisation_id and
-- repository_id, GitHub's ids, which every proof asks by; the names beside them are
-- words), what each run opens (repository, ref, golden_id, empty for the repository's
-- newest published golden), what its agent is asked (prompt, at most 8 KiB, agent,
-- permission_mode), how a run ends (time_limit_s, end_policy, keep_hours), and when it
-- runs: the rule (rule_interval, rule_unit, rule_days, rule_position, rule_kind,
-- rule_at, internal/schedule.Rule), counted from anchor, in the timezone recorded when the
-- rule was last written. next_slot is the next slot to fire, advanced in the transaction
-- that fires one, so a slot is taken once. A paused schedule fires nothing; a deleted one
-- keeps its rows and its runs' history, and its name is free again. epoch fences every
-- write of it.
--
-- workspace_schedule_runs is one run: a scheduled slot (manual 0, unique per schedule and
-- slot by the partial index below, so a second firing of one slot is refused whatever the
-- check before it missed) or one its owner asked now (manual 1). admitted is a run its
-- owner's quotas counted: a refused, skipped or missed slot is recorded ended and
-- admitted 0. state runs firing, starting, running, ending, ended, each bounded; outcome
-- and reason are closed sets. The run copies its schedule's end (time_limit_s,
-- end_policy, keep_hours) when it fires, so an edit never changes a run under way.
-- workspace_id, workspace_name and conversation are written with the workspace, in one
-- transaction; agent_state and the branch and pull request are observations, the guest's
-- word and GitHub's, which decide only this run's end.
--
-- workspace_tasks is what a create asks its workspace's agent to do: the prompt and the
-- permission mode, read once by each launch's reconciler and carried on the launch, kept
-- off workspaces, which every pass, list and log reads.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_schedules (
    id TEXT PRIMARY KEY NOT NULL,
    owner TEXT NOT NULL,
    organisation TEXT NOT NULL,
    owner_id INTEGER NOT NULL CHECK (owner_id > 0),
    organisation_id INTEGER NOT NULL CHECK (organisation_id > 0),
    repository TEXT NOT NULL,
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    name TEXT NOT NULL,
    ref TEXT NOT NULL DEFAULT '',
    golden_id TEXT NOT NULL DEFAULT '',
    prompt TEXT NOT NULL,
    agent TEXT NOT NULL,
    permission_mode TEXT NOT NULL,
    time_limit_s INTEGER NOT NULL CHECK (time_limit_s > 0),
    end_policy TEXT NOT NULL,
    keep_hours INTEGER NOT NULL DEFAULT 0 CHECK (keep_hours >= 0),
    rule_interval INTEGER NOT NULL CHECK (rule_interval BETWEEN 1 AND 12),
    rule_unit TEXT NOT NULL,
    rule_days INTEGER NOT NULL DEFAULT 0 CHECK (rule_days BETWEEN 0 AND 127),
    rule_position TEXT NOT NULL DEFAULT '',
    rule_kind TEXT NOT NULL DEFAULT '',
    rule_at INTEGER NOT NULL CHECK (rule_at BETWEEN 0 AND 1439),
    anchor TEXT NOT NULL,
    timezone TEXT NOT NULL,
    next_slot TEXT NOT NULL DEFAULT '',
    paused_at TEXT NOT NULL DEFAULT '',
    deleted_at TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0)
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_schedules_name_idx ON workspace_schedules(owner_id, name)
    WHERE deleted_at = ''
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedules_due_idx ON workspace_schedules(next_slot)
    WHERE deleted_at = '' AND paused_at = ''
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_schedule_runs (
    id TEXT PRIMARY KEY NOT NULL,
    schedule_id TEXT NOT NULL,
    owner_id INTEGER NOT NULL CHECK (owner_id > 0),
    slot TEXT NOT NULL,
    manual INTEGER NOT NULL DEFAULT 0 CHECK (manual IN (0, 1)),
    admitted INTEGER NOT NULL DEFAULT 0 CHECK (admitted IN (0, 1)),
    state TEXT NOT NULL,
    outcome TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    time_limit_s INTEGER NOT NULL CHECK (time_limit_s > 0),
    end_policy TEXT NOT NULL,
    keep_hours INTEGER NOT NULL DEFAULT 0 CHECK (keep_hours >= 0),
    start_by TEXT NOT NULL,
    workspace_id TEXT NOT NULL DEFAULT '',
    compute_id TEXT NOT NULL DEFAULT '',
    workspace_name TEXT NOT NULL DEFAULT '',
    renamed INTEGER NOT NULL DEFAULT 0 CHECK (renamed IN (0, 1)),
    conversation TEXT NOT NULL DEFAULT '',
    launched_at TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL DEFAULT '',
    ended_at TEXT NOT NULL DEFAULT '',
    agent_state TEXT NOT NULL DEFAULT '',
    agent_event TEXT NOT NULL DEFAULT '',
    agent_at TEXT NOT NULL DEFAULT '',
    agent_seen_at TEXT NOT NULL DEFAULT '',
    branch TEXT NOT NULL DEFAULT '',
    branch_pushed TEXT NOT NULL DEFAULT '',
    pr_number INTEGER NOT NULL DEFAULT 0 CHECK (pr_number >= 0),
    pr_url TEXT NOT NULL DEFAULT '',
    removal TEXT NOT NULL DEFAULT '',
    remove_after TEXT NOT NULL DEFAULT '',
    removal_detail TEXT NOT NULL DEFAULT '',
    suspension TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_schedule_runs_slot_idx ON workspace_schedule_runs(schedule_id, slot)
    WHERE manual = 0
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_schedule_idx ON workspace_schedule_runs(schedule_id, created_at)
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_owner_idx ON workspace_schedule_runs(owner_id, created_at)
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_open_idx ON workspace_schedule_runs(state)
    WHERE state <> 'ended'
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_removal_idx ON workspace_schedule_runs(remove_after)
    WHERE remove_after <> ''
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_schedule_runs_suspension_idx ON workspace_schedule_runs(created_at, id)
    WHERE suspension IN ('due', 'requested', 'refused')
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_tasks (
    workspace_id TEXT PRIMARY KEY NOT NULL,
    prompt TEXT NOT NULL,
    permission_mode TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT
-- +billet:end
