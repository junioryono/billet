-- migration 102: kept assignments
--
-- The twin of internal/state/migrations/0102_kept_assignments.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE kept_assignments (
    target text NOT NULL,
    scale_set_id bigint NOT NULL CHECK (scale_set_id >= 0),
    job_id text NOT NULL CHECK (length(trim(job_id)) > 0),
    run_id bigint NOT NULL DEFAULT 0 CHECK (run_id >= 0),
    request_id bigint NOT NULL CHECK (request_id < 0),
    received_at text NOT NULL,
    PRIMARY KEY (target, scale_set_id, job_id)
);
-- +billet:end
