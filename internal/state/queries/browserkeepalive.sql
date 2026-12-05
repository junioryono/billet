-- Browser context keep-alive: a context's schedule, its runs, and what its signed-in probe
-- answered (migration 122, #1032).

-- name: UpsertBrowserKeepAlive :exec
-- Set a context's keep-alive: its interval, its probe, its next slot and the id of these
-- settings, clearing a pause and the count of unknowns. The same interval and probe set
-- again keep their slot and their settings' id, so an application that sets its keep-alive
-- each time its user signs in neither pushes its slot out nor orphans a run in flight. What the last probe answered is kept
-- while the probe is the same one, and forgotten when the page or a selector changed, since
-- the new probe has found nothing yet.
INSERT INTO browser_keepalive_schedules
   (context_id, application_id, every_s, probe_url, probe_signed_in, probe_signed_out, next_at, settings,
    created_at, created_by, updated_at)
VALUES (@context_id, @application_id, @every_s, @probe_url, @probe_signed_in, @probe_signed_out,
        @next_at, @settings, @at, @by, @at)
ON CONFLICT (context_id) DO UPDATE
   SET every_s = excluded.every_s, probe_url = excluded.probe_url,
       probe_signed_in = excluded.probe_signed_in, probe_signed_out = excluded.probe_signed_out,
       attempts = 0, paused_reason = '', updated_at = excluded.updated_at,
       epoch = browser_keepalive_schedules.epoch + 1,
       next_at = CASE WHEN browser_keepalive_schedules.every_s = excluded.every_s
                       AND browser_keepalive_schedules.probe_url = excluded.probe_url
                       AND browser_keepalive_schedules.probe_signed_in = excluded.probe_signed_in
                       AND browser_keepalive_schedules.probe_signed_out = excluded.probe_signed_out
                      THEN browser_keepalive_schedules.next_at ELSE excluded.next_at END,
       settings = CASE WHEN browser_keepalive_schedules.every_s = excluded.every_s
                        AND browser_keepalive_schedules.probe_url = excluded.probe_url
                        AND browser_keepalive_schedules.probe_signed_in = excluded.probe_signed_in
                        AND browser_keepalive_schedules.probe_signed_out = excluded.probe_signed_out
                       THEN browser_keepalive_schedules.settings ELSE excluded.settings END,
       sign_in = CASE WHEN browser_keepalive_schedules.probe_url <> excluded.probe_url
                       OR browser_keepalive_schedules.probe_signed_in <> excluded.probe_signed_in
                       OR browser_keepalive_schedules.probe_signed_out <> excluded.probe_signed_out
                      THEN '' ELSE browser_keepalive_schedules.sign_in END,
       probed_at = CASE WHEN browser_keepalive_schedules.probe_url <> excluded.probe_url
                         OR browser_keepalive_schedules.probe_signed_in <> excluded.probe_signed_in
                         OR browser_keepalive_schedules.probe_signed_out <> excluded.probe_signed_out
                        THEN '' ELSE browser_keepalive_schedules.probed_at END,
       sign_out_version = CASE WHEN browser_keepalive_schedules.probe_url <> excluded.probe_url
                                OR browser_keepalive_schedules.probe_signed_in <> excluded.probe_signed_in
                                OR browser_keepalive_schedules.probe_signed_out <> excluded.probe_signed_out
                               THEN '' ELSE browser_keepalive_schedules.sign_out_version END,
       needs_sign_in_at = CASE WHEN browser_keepalive_schedules.probe_url <> excluded.probe_url
                                OR browser_keepalive_schedules.probe_signed_in <> excluded.probe_signed_in
                                OR browser_keepalive_schedules.probe_signed_out <> excluded.probe_signed_out
                               THEN '' ELSE browser_keepalive_schedules.needs_sign_in_at END;

-- name: ReadBrowserKeepAlive :one
SELECT context_id, application_id, every_s, probe_url, probe_signed_in, probe_signed_out, next_at,
       attempts, paused_reason, sign_in, probed_at, sign_out_version, needs_sign_in_at, epoch,
       settings, created_at, created_by, updated_at
  FROM browser_keepalive_schedules WHERE context_id = @context_id;

-- name: ListDueBrowserKeepAlives :many
-- The keep-alives due at now and not paused, the most overdue first: what the controller
-- fires.
SELECT context_id, application_id, every_s, probe_url, probe_signed_in, probe_signed_out, next_at,
       attempts, paused_reason, sign_in, probed_at, sign_out_version, needs_sign_in_at, epoch,
       settings, created_at, created_by, updated_at
  FROM browser_keepalive_schedules
 WHERE paused_reason = '' AND next_at <= @now
 ORDER BY next_at, context_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: SetBrowserKeepAliveState :execrows
-- A keep-alive's next slot and what its probes have found, fenced on its epoch.
UPDATE browser_keepalive_schedules
   SET next_at = @next_at, attempts = @attempts, paused_reason = @paused_reason, sign_in = @sign_in,
       probed_at = @probed_at, sign_out_version = @sign_out_version,
       needs_sign_in_at = @needs_sign_in_at, updated_at = @updated_at, epoch = epoch + 1
 WHERE context_id = @context_id AND epoch = @epoch;

-- name: DeleteBrowserKeepAlive :execrows
DELETE FROM browser_keepalive_schedules WHERE context_id = @context_id;

-- name: DeleteBrowserKeepAlivesOfApplication :exec
DELETE FROM browser_keepalive_schedules WHERE application_id = @application_id;

-- name: InsertBrowserKeepAliveRun :exec
INSERT INTO browser_keepalive_runs
   (id, context_id, application_id, slot, settings, session_id, answer, reason, created_at, ended_at)
VALUES (@id, @context_id, @application_id, @slot, @settings, @session_id, @answer, @reason, @created_at,
        @ended_at);

-- name: ReadBrowserKeepAliveRun :one
SELECT id, context_id, application_id, slot, settings, session_id, answer, reason, created_at, ended_at
  FROM browser_keepalive_runs WHERE id = @id;

-- name: LatestBrowserKeepAliveRun :one
-- A context's newest run, which its view shows.
SELECT id, context_id, application_id, slot, settings, session_id, answer, reason, created_at, ended_at
  FROM browser_keepalive_runs WHERE context_id = @context_id
 ORDER BY created_at DESC, id DESC
 LIMIT 1;

-- name: LatestBrowserKeepAliveSessionRun :one
-- A context's newest run that started a session: the one whose answer speaks for its
-- keep-alive now.
SELECT id FROM browser_keepalive_runs WHERE context_id = @context_id AND session_id <> ''
 ORDER BY created_at DESC, id DESC
 LIMIT 1;

-- name: SetBrowserKeepAliveRunAnswer :execrows
-- A run's probe answer, written once.
UPDATE browser_keepalive_runs SET answer = @answer, reason = @reason
 WHERE id = @id AND answer = '';

-- name: EndBrowserKeepAliveRun :execrows
-- A run ended, with the probe's answer when none was recorded (a session that ended before
-- its probe answered), written once.
UPDATE browser_keepalive_runs
   SET ended_at = @ended_at,
       answer = CASE WHEN answer = '' THEN @answer ELSE answer END,
       reason = CASE WHEN answer = '' THEN @reason ELSE reason END
 WHERE id = @id AND ended_at = '';

-- name: CountBrowserKeepAliveStartsSince :one
-- The keep-alive sessions every context of the deployment started after since: what one
-- window's cap counts.
SELECT CAST(COUNT(*) AS BIGINT) FROM browser_keepalive_runs
 WHERE session_id <> '' AND created_at > @since;

-- name: PruneBrowserKeepAliveRuns :exec
-- Every ended run from before before, any context's, a deleted one's included: nothing
-- reads them any more, and none is inside a window's count. A run still open is kept until
-- its session ends it.
DELETE FROM browser_keepalive_runs WHERE ended_at <> '' AND created_at < @before;
