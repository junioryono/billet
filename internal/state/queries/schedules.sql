-- Workspace schedules, their runs, and the task a create asks its workspace's agent to do
-- (migration 118, #1321). Every time is alloc's fixed-width UTC timestamp, so text order
-- is time order.

-- name: InsertWorkspaceSchedule :exec
INSERT INTO workspace_schedules
   (id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
    golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
    rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
    next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch)
VALUES (@id, @owner, @organisation, @owner_id, @organisation_id, @repository, @repository_id,
        @name, @ref, @golden_id, @prompt, @agent, @permission_mode, @time_limit_s, @end_policy,
        @keep_hours, @rule_interval, @rule_unit, @rule_days, @rule_position, @rule_kind, @rule_at,
        @anchor, @timezone, @next_slot, '', '', @created_by, @created_at, @created_at, 0);

-- name: ReadWorkspaceSchedule :one
SELECT id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
       golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
       rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
       next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch
  FROM workspace_schedules WHERE id = @id;

-- name: ListWorkspaceSchedulesOfOwner :many
-- One owner's schedules by name, deleted ones only when asked for.
SELECT id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
       golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
       rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
       next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch
  FROM workspace_schedules
 WHERE owner_id = @owner_id AND (CAST(@include_deleted AS BIGINT) = 1 OR deleted_at = '')
 ORDER BY name, created_at
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountWorkspaceSchedulesOfOwner :one
-- The schedules an owner keeps, which their quota counts: a deleted one is not kept.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedules
 WHERE owner_id = @owner_id AND deleted_at = '';

-- name: ListDueWorkspaceSchedules :many
-- Every schedule whose next slot has come, earliest first: what a pass fires.
SELECT id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
       golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
       rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
       next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch
  FROM workspace_schedules
 WHERE deleted_at = '' AND paused_at = '' AND next_slot <> '' AND next_slot <= @now
 ORDER BY next_slot, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: SetWorkspaceSchedule :execrows
-- Write a schedule's mutable facts, fenced on its epoch.
UPDATE workspace_schedules
   SET ref = @ref, golden_id = @golden_id, prompt = @prompt, permission_mode = @permission_mode,
       time_limit_s = @time_limit_s, end_policy = @end_policy, keep_hours = @keep_hours,
       rule_interval = @rule_interval, rule_unit = @rule_unit, rule_days = @rule_days,
       rule_position = @rule_position, rule_kind = @rule_kind, rule_at = @rule_at,
       anchor = @anchor, timezone = @timezone, next_slot = @next_slot, paused_at = @paused_at,
       deleted_at = @deleted_at, updated_at = @updated_at, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: InsertWorkspaceScheduleRun :exec
INSERT INTO workspace_schedule_runs
   (id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
    time_limit_s, end_policy, keep_hours, start_by, ended_at, created_at)
VALUES (@id, @schedule_id, @owner_id, @slot, @manual, @admitted, @state, @outcome, @reason, 0,
        @time_limit_s, @end_policy, @keep_hours, @start_by, @ended_at, @created_at);

-- name: ReadWorkspaceScheduleRun :one
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs WHERE id = @id;

-- name: ListWorkspaceScheduleRuns :many
-- One schedule's runs, newest first.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs
 WHERE schedule_id = @schedule_id
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListOpenWorkspaceScheduleRuns :many
-- Every run not yet ended, oldest first: what the controller carries one step.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs
 WHERE state <> 'ended'
 ORDER BY created_at, id;

-- name: ListDueWorkspaceScheduleRemovals :many
-- Every ended run whose kept workspace's removal has come and is not yet asked.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs
 WHERE remove_after <> '' AND remove_after <= @now AND removal = ''
 ORDER BY remove_after, id;

-- name: ListOpenWorkspaceScheduleSuspensions :many
-- Every ended run whose workspace's suspend is due or asked and not yet proved moot by the
-- workspace: a run billet ended before its agent finished, whose workspace stays.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs
 WHERE suspension IN ('due', 'requested', 'refused')
 ORDER BY created_at, id;

-- name: ListAskedWorkspaceScheduleRemovals :many
-- Every run whose workspace's removal was asked and whose end is not yet known.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request
  FROM workspace_schedule_runs
 WHERE removal = 'requested'
 ORDER BY created_at, id;

-- name: CountOpenRunsOfSchedule :one
-- A schedule's runs not yet ended, which a slot it overlaps is skipped for.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedule_runs
 WHERE schedule_id = @schedule_id AND state <> 'ended';

-- name: CountOpenAdmittedRunsOfOwner :one
-- An owner's admitted runs not yet ended, which the concurrency quota counts.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedule_runs
 WHERE owner_id = @owner_id AND admitted = 1 AND state <> 'ended';

-- name: ListAdmittedRunStartsOfOwner :many
-- When each of an owner's admitted runs since a time began, which the day's quota counts.
SELECT created_at FROM workspace_schedule_runs
 WHERE owner_id = @owner_id AND admitted = 1 AND created_at > @since
 ORDER BY created_at;

-- name: SetWorkspaceScheduleRun :execrows
-- Write a run's mutable facts, fenced on its epoch.
UPDATE workspace_schedule_runs
   SET state = @state, outcome = @outcome, reason = @reason, admitted = @admitted,
       start_by = @start_by, workspace_id = @workspace_id, compute_id = @compute_id,
       launched_at = @launched_at,
       workspace_name = @workspace_name, renamed = @renamed, conversation = @conversation,
       started_at = @started_at, ended_at = @ended_at, agent_state = @agent_state,
       agent_event = @agent_event, agent_at = @agent_at, agent_seen_at = @agent_seen_at,
       branch = @branch, branch_pushed = @branch_pushed, pr_number = @pr_number, pr_url = @pr_url,
       removal = @removal, remove_after = @remove_after, removal_detail = @removal_detail,
       suspension = @suspension, agent_restarts = @agent_restarts, agent_owner_starts = @agent_owner_starts,
       agent_owner_start_request = @agent_owner_start_request,
       epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: CountProvedHomesOfOwner :one
-- How many of an owner's workspaces in an organisation, removed ones among them, ever proved
-- the conversation's home mounted: none is an owner who never signed in from a workspace.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE owner_id = @owner_id AND organisation_id = @organisation_id AND conversation_home <> '';

-- name: CountOpenWorkspacesNamed :one
-- An owner's workspaces in an organisation, not destroyed or failed, that hold a name, which
-- the name index refuses a second of: what a run's workspace name is suffixed past.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE organisation = @organisation AND owner = @owner AND name = @name
   AND state NOT IN ('destroyed', 'failed');

-- name: InsertWorkspaceTask :exec
INSERT INTO workspace_tasks (workspace_id, prompt, permission_mode, created_at)
VALUES (@workspace_id, @prompt, @permission_mode, @created_at);

-- name: DeleteWorkspaceTask :exec
-- Drop a workspace's task: its run ended before the workspace ran, so a launch sent after
-- asks nothing.
DELETE FROM workspace_tasks WHERE workspace_id = @workspace_id;

-- name: FenceWorkspaceComputeUnsent :execrows
-- Move a compute's epoch while no launch has claimed it, so a dispatch that read what its
-- launch carries before this is fenced out and reads it again.
UPDATE workspace_computes SET epoch = epoch + 1 WHERE id = @id AND phase = 'placed';

-- name: ReadWorkspaceTask :one
SELECT workspace_id, prompt, permission_mode, created_at
  FROM workspace_tasks WHERE workspace_id = @workspace_id;
