-- Browser sessions: an application's run of a browser, a fork of a browser golden its
-- compute lease runs (migration 101, #1022).

-- name: InsertBrowserSession :exec
INSERT INTO browser_sessions
   (id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
    asked, learn, idle_timeout_s, deadline, start_by, last_activity_at, created_at, persist,
    from_version, keep_alive_run)
VALUES (@id, @application_id, @key_id, @context_id, @interactive, @golden_id, @state, 0,
        @compute_id, @asked, @learn, @idle_timeout_s, @deadline, @start_by, @last_activity_at,
        @created_at, @persist, @from_version, @keep_alive_run);

-- name: ReadBrowserSession :one
SELECT id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
       asked, learn, identity, launch, product, idle_timeout_s, deadline, start_by,
       last_activity_at, request, release_reason, requested_by, requested_at, restore_ms,
       start_ms, created_at, started_at, ended_at, detail, persist, from_version, keep_alive_run
  FROM browser_sessions WHERE id = @id;

-- name: ReadBrowserSessionOfCompute :one
-- The session a browser session's compute runs, which the compute's end decides.
SELECT id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
       asked, learn, identity, launch, product, idle_timeout_s, deadline, start_by,
       last_activity_at, request, release_reason, requested_by, requested_at, restore_ms,
       start_ms, created_at, started_at, ended_at, detail, persist, from_version, keep_alive_run
  FROM browser_sessions WHERE compute_id = @compute_id;

-- name: ListOpenBrowserSessions :many
-- Every session not yet ended, oldest first: what the controller carries one step.
SELECT id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
       asked, learn, identity, launch, product, idle_timeout_s, deadline, start_by,
       last_activity_at, request, release_reason, requested_by, requested_at, restore_ms,
       start_ms, created_at, started_at, ended_at, detail, persist, from_version, keep_alive_run
  FROM browser_sessions
 WHERE state NOT IN ('released', 'failed')
 ORDER BY created_at, id;

-- name: ListBrowserSessions :many
-- The newest sessions first, every application's, ended ones only when asked for.
SELECT id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
       asked, learn, identity, launch, product, idle_timeout_s, deadline, start_by,
       last_activity_at, request, release_reason, requested_by, requested_at, restore_ms,
       start_ms, created_at, started_at, ended_at, detail, persist, from_version, keep_alive_run
  FROM browser_sessions
 WHERE (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('released', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListBrowserSessionsOfApplication :many
-- One application's newest sessions first, ended ones only when asked for.
SELECT id, application_id, key_id, context_id, interactive, golden_id, state, epoch, compute_id,
       asked, learn, identity, launch, product, idle_timeout_s, deadline, start_by,
       last_activity_at, request, release_reason, requested_by, requested_at, restore_ms,
       start_ms, created_at, started_at, ended_at, detail, persist, from_version, keep_alive_run
  FROM browser_sessions
 WHERE application_id = @application_id
   AND (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('released', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountOpenBrowserSessionsOfApplication :one
-- An application's sessions that still count against its concurrency quota: every one
-- not ended, which a session is only once its compute is proved gone.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_sessions
 WHERE application_id = @application_id AND state NOT IN ('released', 'failed');

-- name: ListBrowserSessionStartsSince :many
-- When each of an application's sessions created after since was created, which its rate
-- quota counts: one created exactly a minute ago has left the minute.
SELECT created_at FROM browser_sessions
 WHERE application_id = @application_id AND created_at > @since
 ORDER BY created_at;

-- name: SetBrowserSession :execrows
-- Write a session's state and facts, fenced on its epoch.
UPDATE browser_sessions
   SET state = @state, identity = @identity, launch = @launch, product = @product,
       last_activity_at = @last_activity_at, request = @request,
       release_reason = @release_reason, requested_by = @requested_by,
       requested_at = @requested_at, restore_ms = @restore_ms, start_ms = @start_ms,
       started_at = @started_at, ended_at = @ended_at, detail = @detail, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: RecordBrowserSessionActivity :execrows
-- A session's last activity, moved forward only, and only while it is open.
UPDATE browser_sessions
   SET last_activity_at = @at
 WHERE id = @id AND last_activity_at < @at AND state NOT IN ('released', 'failed');

-- name: RecordNodeBrowserCapability :exec
-- What a registration said it can do with browser sessions, written in the
-- registration's own transaction beside its workspace capability.
UPDATE nodes SET runs_browsers = @runs_browsers WHERE name = @name;
