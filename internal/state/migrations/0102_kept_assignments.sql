-- migration 102: kept assignments
--
-- KEPT ASSIGNMENTS (#950, ADR-045): a job GitHub.com has assigned to a scale set that
-- billet has acknowledged and that no runner has started yet. GitHub hands a direct
-- assignment over with no acquisition and no way to give it back, so billet owes it a
-- runner from the moment the message carrying it is acknowledged; this row is that
-- debt, written before the acknowledgement. GitHub cancels an assignment no runner has
-- taken after five minutes and assigns the job again under a new job id (measured,
-- docs/reference/records/assignment-protocol.md), so a row ends only on GitHub's word: a
-- JobStarted or a JobCompleted naming its job id. received_at is when billet first
-- received the assignment, kept on a redelivery, and is what the listener counts its
-- five minutes from; it decides when the tier buys a runner for it ahead of the
-- admission order, and nothing else.
--
-- KEYED BY THE SCALE SET IT WAS ASSIGNED TO, by GitHub's id within its target (the
-- target's GitHub path), never by the tier: an assignment is the scale set's (U9), a
-- tier can come to answer to another scale set, and a scale set deleted takes its
-- assignments with it, which `billet teardown` forgets by the id it deleted. A set made
-- again has a new id, so the rows of one that is gone are never read again.
--
-- request_id is the negative scheduler identity the job id holds (migration 26), for a
-- reader of the row; run_id is the workflow run, which an end naming another run never
-- matches.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE kept_assignments (
    target TEXT NOT NULL,
    scale_set_id INTEGER NOT NULL CHECK (scale_set_id >= 0),
    job_id TEXT NOT NULL CHECK (length(trim(job_id)) > 0),
    run_id INTEGER NOT NULL DEFAULT 0 CHECK (run_id >= 0),
    request_id INTEGER NOT NULL CHECK (request_id < 0),
    received_at TEXT NOT NULL,
    PRIMARY KEY (target, scale_set_id, job_id)
) STRICT
-- +billet:end
