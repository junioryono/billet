-- The jobs a list shows: the control plane's API (ADR-034) pages through them,
-- newest first.

-- name: ListJobSummaries :many
-- One page of the jobs billet was assigned in [@since, @until), newest
-- assignment first, at or before @upto and after the cursor (@after_queued_at,
-- @after_lease), the last row of the page before. The first page passes @until
-- as @upto and an empty cursor, which no row's queued_at equals.
--
-- WINDOWED AND ORDERED ON queued_at, billet's clock when the job was assigned,
-- which every row has (NOT NULL since migration 4), so a job still queued at
-- GitHub's end or still running is listed too. lease_id breaks ties, so a page
-- boundary between two rows assigned in the same instant neither repeats nor
-- skips one. THE CURSOR IS A RANGE, NOT AN OR: queued_at <= @upto bounds the
-- scan of job_history_queued_idx from the cursor down, and the NOT drops what
-- the page before already held at the cursor's own instant, so a deep page does
-- not rescan every row above it.
--
-- ONLY THE TIER IS FILTERED HERE, being billet's own name. A repository or a
-- workflow is GitHub's, compared without case, which a portable statement cannot
-- do without the PostgreSQL server's locale deciding what lower case is; the
-- caller compares those in Go, row by row, as it decides who may see each row.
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
   AND h.queued_at <= CAST(@upto AS TEXT)
   AND NOT (h.queued_at = CAST(@after_queued_at AS TEXT) AND h.lease_id >= CAST(@after_lease AS TEXT))
   AND (CAST(@tier AS TEXT) = '' OR h.tier = CAST(@tier AS TEXT))
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);
