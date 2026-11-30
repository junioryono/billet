-- migration 86: workspaces
--
-- WORKSPACES AND GOLDENS (ADR-017, #509): a workspace is a resource of its own, not a
-- lease with a longer TTL, so it has tables of its own rather than rows in `leases`.
-- A job lease's state machine (a TTL, a reap to quarantine, custody that ends compute,
-- job_history, a runner recovered through GitHub) is wrong for a workspace at every
-- step, and a workspace outlives each VMM that runs it: a suspension releases its
-- compute and keeps its generation, and a resume is a new VMM.
--
-- workspaces is the resource: who owns it, which golden it came from, the volume that
-- holds its checkout, and where in its life it is. `request` is the explicit request
-- that names it (suspend, resume, destroy), because only such a request stops or
-- deletes a workspace; a timer never does, and idle_warned_at records the warning
-- idle time produces instead. volume_holder is the one compute or generation that may
-- attach the volume, the exclusivity a fork's fallback transfers under the epoch.
--
-- workspace_computes is the compute lease kind: one row per VMM a workspace or a
-- golden build ran, charged to its host from the moment it is placed until a proof
-- that its compute is gone (gone_proof: teardown_stopped, inventory_absent, or
-- operator_forced for a decommissioned host) or a result proving it never started
-- (`refused`). It has no TTL
-- and no expiry, because silence from a host proves nothing about a VMM there.
-- Every capacity sum reads this table beside `leases` (the UNION ALL in nodes.sql
-- and leases.sql), and a structural test refuses one that does not.
--
-- workspace_generations is a suspension: what a suspend captured, digested, and
-- whether it may run. A generation runs at most once, so a resume claims it before
-- any load and a claim is never undone; the partial unique index allows one claim
-- per workspace, and `eligible` is written only once its source compute is proved
-- gone. goldens is a golden's ledger record, the manifest every restore carries back
-- to the node (#508): the evidence the node holding the golden-build compute reported
-- for it, accepted from that node alone; `shared` records that the golden was made
-- fetchable through its store, until which only a host holding a copy restores it.
-- golden_copies is where each golden is
-- published, which removal and the reclaim sweep read; workspace_views is the
-- immutable view of a checkout a fork copies from; node_fingerprints is each host's
-- compatibility fingerprint for an image, which a restore must match exactly.
--
-- The vocabularies (state, phase, kind) are closed in Go rather than by a CHECK, for
-- the reason migration 35 gives: SQLite cannot extend a column CHECK in place.
--
-- NO FOREIGN KEYS AND NO VIEW. A PostgreSQL restore from an archive taken before
-- this migration drops the tables its dump does not name, one DROP TABLE ... RESTRICT
-- each, and a dependency onto them from anything kept would make that refuse.
--
-- nodes gains what a registration says it can do with workspaces: whether it runs
-- them, whether it builds goldens, and the store its goldens share through.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspaces (
    id TEXT PRIMARY KEY NOT NULL,
    owner TEXT NOT NULL,
    organisation TEXT NOT NULL,
    repository TEXT NOT NULL,
    name TEXT NOT NULL,
    golden_id TEXT NOT NULL,
    volume TEXT NOT NULL,
    volume_holder TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    current_compute TEXT NOT NULL DEFAULT '',
    request TEXT NOT NULL DEFAULT '',
    requested_by TEXT NOT NULL DEFAULT '',
    requested_at TEXT NOT NULL DEFAULT '',
    forked_from TEXT NOT NULL DEFAULT '',
    fork_view TEXT NOT NULL DEFAULT '',
    branch TEXT NOT NULL DEFAULT '',
    recovery TEXT NOT NULL DEFAULT '',
    last_activity_at TEXT NOT NULL DEFAULT '',
    idle_warned_at TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    destroyed_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspaces_name_idx ON workspaces(organisation, owner, name)
    WHERE state NOT IN ('destroyed', 'failed')
-- +billet:end

-- +billet:statement
CREATE INDEX workspaces_open_idx ON workspaces(state)
    WHERE state NOT IN ('destroyed', 'failed')
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_computes (
    id TEXT PRIMARY KEY NOT NULL,
    kind TEXT NOT NULL,
    workspace_id TEXT NOT NULL DEFAULT '',
    golden_id TEXT NOT NULL DEFAULT '',
    generation_id TEXT NOT NULL DEFAULT '',
    node TEXT NOT NULL,
    site TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL,
    store_id TEXT NOT NULL DEFAULT '',
    vcpu INTEGER NOT NULL CHECK (vcpu > 0),
    memory INTEGER NOT NULL CHECK (memory > 0),
    phase TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    holder_incarnation TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    launched_at TEXT NOT NULL DEFAULT '',
    stopping_at TEXT NOT NULL DEFAULT '',
    gone_at TEXT NOT NULL DEFAULT '',
    gone_proof TEXT NOT NULL DEFAULT '',
    operator TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_open_idx ON workspace_computes(node)
    WHERE phase NOT IN ('gone', 'refused')
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_workspace_idx ON workspace_computes(workspace_id)
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_generations (
    id TEXT PRIMARY KEY NOT NULL,
    workspace_id TEXT NOT NULL,
    source_compute TEXT NOT NULL,
    node TEXT NOT NULL,
    store_id TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',
    record_digest TEXT NOT NULL DEFAULT '',
    state_digest TEXT NOT NULL DEFAULT '',
    memory_digest TEXT NOT NULL DEFAULT '',
    system_snap TEXT NOT NULL DEFAULT '',
    volume_snap TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    claimed_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    completed_at TEXT NOT NULL DEFAULT '',
    claimed_at TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_generations_claim_idx ON workspace_generations(workspace_id)
    WHERE state = 'claimed'
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_generations_writing_idx ON workspace_generations(workspace_id)
    WHERE state = 'writing'
-- +billet:end

-- +billet:statement
CREATE TABLE goldens (
    id TEXT PRIMARY KEY NOT NULL,
    scope TEXT NOT NULL,
    image TEXT NOT NULL,
    vcpu INTEGER NOT NULL CHECK (vcpu > 0),
    memory INTEGER NOT NULL CHECK (memory > 0),
    provider TEXT NOT NULL,
    builder_compute TEXT NOT NULL,
    node TEXT NOT NULL,
    store_id TEXT NOT NULL DEFAULT '',
    snapshot TEXT NOT NULL,
    deployment TEXT NOT NULL DEFAULT '',
    disk TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',
    record_digest TEXT NOT NULL DEFAULT '',
    state_digest TEXT NOT NULL DEFAULT '',
    memory_digest TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    shared INTEGER NOT NULL DEFAULT 0 CHECK (shared IN (0, 1)),
    requested_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    published_at TEXT NOT NULL DEFAULT '',
    retired_at TEXT NOT NULL DEFAULT '',
    removed_at TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE golden_copies (
    golden_id TEXT NOT NULL,
    node TEXT NOT NULL,
    state TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (golden_id, node)
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_views (
    id TEXT PRIMARY KEY NOT NULL,
    workspace_id TEXT NOT NULL,
    compute_id TEXT NOT NULL,
    node TEXT NOT NULL,
    store_id TEXT NOT NULL DEFAULT '',
    snap TEXT NOT NULL DEFAULT '',
    for_workspace TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    released_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE node_fingerprints (
    node TEXT NOT NULL,
    image TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    node_epoch INTEGER NOT NULL CHECK (node_epoch >= 0),
    observed_at TEXT NOT NULL,
    PRIMARY KEY (node, image)
) STRICT
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN runs_workspaces INTEGER NOT NULL DEFAULT 0 CHECK (runs_workspaces IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN builds_goldens INTEGER NOT NULL DEFAULT 0 CHECK (builds_goldens IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN golden_store TEXT NOT NULL DEFAULT ''
-- +billet:end
