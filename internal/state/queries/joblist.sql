-- The jobs a list shows: the control plane's API (ADR-034) pages through them,
-- newest first, with the filters a person asks for.

-- name: ListJobSummaries :many
-- One page of the jobs billet was assigned in [@since, @until), newest
-- assignment first, after the cursor (@after_queued_at, @after_lease), which is
-- the last row of the page before; an empty @after_queued_at is the first page.
--
-- WINDOWED AND ORDERED ON queued_at, billet's clock when the job was assigned,
-- which every row has (NOT NULL since migration 4) and job_history_queued_idx
-- covers, so a job still queued at GitHub's end or still running is listed too.
-- lease_id breaks ties, so a page boundary between two rows assigned in the same
-- instant neither repeats nor skips one.
--
-- EVERY FILTER IS EMPTY FOR NONE, and each is the person's own narrowing, never
-- their authorisation: who may see which repository is decided row by row by the
-- caller, which therefore never reads a page this query cut short as all there
-- is. The repository compares case-insensitively, as GitHub names do; the
-- workflow is owner/name/path, matching every ref of it, or one ref exactly.
--
-- THE RUN IS THE ONE THAT STARTED (github_run_id), never run_id, the run the
-- lease was assigned: for a pooled lease that can be another repository's job,
-- and this list is read by people authorised for one repository at a time.
--
-- has_usage SAYS WHETHER A REPORT EXISTS, as ListJobFacts' does: a zero here is
-- both a report that measured zero and no report at all.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt, h.result,
       COALESCE(h.conclusion, '') AS conclusion, h.disruption, h.queued_at,
       COALESCE(h.assigned_at, '') AS assigned_at, COALESCE(h.started_at, '') AS started_at,
       COALESCE(h.finished_at, '') AS finished_at, h.result_at, h.vcpu, h.memory,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND (CAST(@after_queued_at AS TEXT) = ''
        OR h.queued_at < CAST(@after_queued_at AS TEXT)
        OR (h.queued_at = CAST(@after_queued_at AS TEXT) AND h.lease_id < CAST(@after_lease AS TEXT)))
   AND (CAST(@repo AS TEXT) = '' OR LOWER(COALESCE(h.repo, '')) = LOWER(CAST(@repo AS TEXT)))
   AND (CAST(@tier AS TEXT) = '' OR h.tier = CAST(@tier AS TEXT))
   AND (CAST(@workflow AS TEXT) = ''
        OR h.workflow_ref = CAST(@workflow AS TEXT)
        OR SUBSTR(h.workflow_ref, 1, LENGTH(CAST(@workflow AS TEXT)) + 1) = CAST(@workflow AS TEXT) || '@')
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);
