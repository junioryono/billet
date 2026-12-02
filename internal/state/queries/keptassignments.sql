-- Kept assignments (migration 103, #950).
--
-- A job GitHub.com assigned to a scale set, acknowledged by billet and not yet started
-- by any runner, keyed by the scale set's GitHub id within its target. A row is written
-- before the message carrying the assignment is acknowledged, and ended only on
-- GitHub's word: a JobStarted or JobCompleted that names its job id, or the scale set's
-- deletion GitHub acknowledged.
--
-- ONE STATEMENT FOR A MESSAGE'S ROWS, for RecordJobDestinations' reason: a write
-- transaction holds the writer slot (SQLite) or the deployment's write lock
-- (PostgreSQL) for every round trip it makes, and one message has carried 40
-- assignments (assignment-protocol.md, C3). The caller packs fixed-width records end
-- to end (internal/alloc packKept: the job id space-padded to 64 characters, the run
-- id as 19 zero-padded digits, the request id's magnitude the same way, and the
-- receipt time as alloc's 30-character fixed-width UTC timestamp, 132 characters a
-- record), and the recursive list below cuts one off the front at each step, carrying
-- the rest.

-- name: KeepAssignments :exec
-- Record each assignment in the packed list, keeping the first receipt of any already
-- recorded: a redelivered message must not restart an assignment's five minutes.
WITH RECURSIVE slot (n, rec, rest) AS (
    SELECT 0, substr(CAST(@packed AS TEXT), 1, 132),
           substr(CAST(@packed AS TEXT), 133)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, substr(rest, 1, 132), substr(rest, 133)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
)
INSERT INTO kept_assignments (target, scale_set_id, job_id, run_id, request_id, received_at)
SELECT CAST(@target AS TEXT), CAST(@scale_set_id AS BIGINT),
       rtrim(substr(rec, 1, 64)),
       CAST(substr(rec, 65, 19) AS BIGINT),
       0 - CAST(substr(rec, 84, 19) AS BIGINT),
       substr(rec, 103, 30)
  FROM slot WHERE true
ON CONFLICT (target, scale_set_id, job_id) DO NOTHING;

-- name: EndKeptAssignments :execrows
-- End the scale set's kept assignments the packed list names, each a job id space-padded to
-- 64 characters and the run the event named as 19 zero-padded digits, zero for none:
-- GitHub said a runner started each, or that each is over. NEVER ACROSS RUNS: a row
-- and an event that both name a run end together only when it is the same one.
WITH RECURSIVE slot (n, id, run, rest) AS (
    SELECT 0, rtrim(substr(CAST(@packed AS TEXT), 1, 64)),
           CAST(substr(CAST(@packed AS TEXT), 65, 19) AS BIGINT),
           substr(CAST(@packed AS TEXT), 84)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, rtrim(substr(rest, 1, 64)), CAST(substr(rest, 65, 19) AS BIGINT), substr(rest, 84)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
)
DELETE FROM kept_assignments
 WHERE target = CAST(@target AS TEXT) AND scale_set_id = CAST(@scale_set_id AS BIGINT)
   AND EXISTS (SELECT 1 FROM slot
                WHERE slot.id = kept_assignments.job_id
                  AND (slot.run = 0 OR kept_assignments.run_id = 0 OR slot.run = kept_assignments.run_id));

-- name: ListKeptAssignments :many
-- One scale set's kept assignments, the first received first.
SELECT job_id, run_id, request_id, received_at
  FROM kept_assignments
 WHERE target = @target AND scale_set_id = @scale_set_id
 ORDER BY received_at, job_id;

-- name: ForgetKeptAssignments :execrows
-- Every kept assignment of a scale set GitHub acknowledged deleting.
DELETE FROM kept_assignments WHERE target = @target AND scale_set_id = @scale_set_id;

-- name: CountKeptCover :one
-- What a tier's runners cover of its kept assignments, IN ONE STATEMENT: every runner
-- GitHub can route a job to (CountActiveRunnersAt's predicate), how many of those a
-- pool record says are no longer free to take one (busy with a job, or being
-- retired), and how many are running a job, which GitHub's count of what the tier is
-- assigned includes. A busy record whose lease has ended counts in neither: counted in the
-- second alone, it made a free runner look claimed and a kept assignment look
-- uncovered (Codex review, 2026-12-02).
SELECT CAST((SELECT COUNT(*) FROM leases l
              WHERE l.tier = @tier AND l.phase NOT IN ('capacity','done','failed')
                AND l.deregistered = 0) AS BIGINT) AS active,
       CAST((SELECT COUNT(*) FROM leases l JOIN pool_runners p ON p.lease_id = l.id
              WHERE l.tier = @tier AND l.phase NOT IN ('capacity','done','failed')
                AND l.deregistered = 0 AND p.status <> 'idle') AS BIGINT) AS claimed,
       CAST((SELECT COUNT(*) FROM leases l JOIN pool_runners p ON p.lease_id = l.id
              WHERE l.tier = @tier AND l.phase NOT IN ('capacity','done','failed')
                AND l.deregistered = 0 AND p.status = 'busy') AS BIGINT) AS busy;
