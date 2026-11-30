-- migration 86: workspaces
--
-- The twin of internal/state/migrations/0086_workspaces.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspaces (
    id text PRIMARY KEY NOT NULL,
    owner text NOT NULL,
    organisation text NOT NULL,
    repository text NOT NULL,
    name text NOT NULL,
    golden_id text NOT NULL,
    volume text NOT NULL,
    volume_holder text NOT NULL DEFAULT '',
    state text NOT NULL,
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    current_compute text NOT NULL DEFAULT '',
    request text NOT NULL DEFAULT '',
    requested_by text NOT NULL DEFAULT '',
    requested_at text NOT NULL DEFAULT '',
    forked_from text NOT NULL DEFAULT '',
    fork_view text NOT NULL DEFAULT '',
    branch text NOT NULL DEFAULT '',
    recovery text NOT NULL DEFAULT '',
    last_activity_at text NOT NULL DEFAULT '',
    idle_warned_at text NOT NULL DEFAULT '',
    created_by text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    updated_at text NOT NULL,
    destroyed_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspaces_name_idx ON workspaces(organisation, owner, name)
    WHERE state NOT IN ('destroyed', 'failed');
-- +billet:end

-- +billet:statement
CREATE INDEX workspaces_open_idx ON workspaces(state)
    WHERE state NOT IN ('destroyed', 'failed');
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_computes (
    id text PRIMARY KEY NOT NULL,
    kind text NOT NULL,
    workspace_id text NOT NULL DEFAULT '',
    golden_id text NOT NULL DEFAULT '',
    generation_id text NOT NULL DEFAULT '',
    node text NOT NULL,
    site text NOT NULL DEFAULT '',
    provider text NOT NULL,
    store_id text NOT NULL DEFAULT '',
    vcpu bigint NOT NULL CHECK (vcpu > 0),
    memory bigint NOT NULL CHECK (memory > 0),
    phase text NOT NULL,
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    holder_incarnation text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    launched_at text NOT NULL DEFAULT '',
    stopping_at text NOT NULL DEFAULT '',
    gone_at text NOT NULL DEFAULT '',
    gone_proof text NOT NULL DEFAULT '',
    operator text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_open_idx ON workspace_computes(node)
    WHERE phase NOT IN ('gone', 'refused');
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_workspace_idx ON workspace_computes(workspace_id);
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_generations (
    id text PRIMARY KEY NOT NULL,
    workspace_id text NOT NULL,
    source_compute text NOT NULL,
    node text NOT NULL,
    store_id text NOT NULL DEFAULT '',
    fingerprint text NOT NULL DEFAULT '',
    record_digest text NOT NULL DEFAULT '',
    state_digest text NOT NULL DEFAULT '',
    memory_digest text NOT NULL DEFAULT '',
    system_snap text NOT NULL DEFAULT '',
    volume_snap text NOT NULL DEFAULT '',
    state text NOT NULL,
    claimed_by text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    completed_at text NOT NULL DEFAULT '',
    claimed_at text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_generations_claim_idx ON workspace_generations(workspace_id)
    WHERE state = 'claimed';
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_generations_writing_idx ON workspace_generations(workspace_id)
    WHERE state = 'writing';
-- +billet:end

-- +billet:statement
CREATE TABLE goldens (
    id text PRIMARY KEY NOT NULL,
    scope text NOT NULL,
    image text NOT NULL,
    vcpu bigint NOT NULL CHECK (vcpu > 0),
    memory bigint NOT NULL CHECK (memory > 0),
    provider text NOT NULL,
    builder_compute text NOT NULL,
    node text NOT NULL,
    store_id text NOT NULL DEFAULT '',
    snapshot text NOT NULL,
    deployment text NOT NULL DEFAULT '',
    disk text NOT NULL DEFAULT '',
    fingerprint text NOT NULL DEFAULT '',
    record_digest text NOT NULL DEFAULT '',
    state_digest text NOT NULL DEFAULT '',
    memory_digest text NOT NULL DEFAULT '',
    state text NOT NULL,
    shared bigint NOT NULL DEFAULT 0 CHECK (shared IN (0, 1)),
    requested_by text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    published_at text NOT NULL DEFAULT '',
    retired_at text NOT NULL DEFAULT '',
    removed_at text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE TABLE golden_copies (
    golden_id text NOT NULL,
    node text NOT NULL,
    state text NOT NULL,
    updated_at text NOT NULL,
    PRIMARY KEY (golden_id, node)
);
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_views (
    id text PRIMARY KEY NOT NULL,
    workspace_id text NOT NULL,
    compute_id text NOT NULL,
    node text NOT NULL,
    store_id text NOT NULL DEFAULT '',
    snap text NOT NULL DEFAULT '',
    for_workspace text NOT NULL,
    state text NOT NULL,
    created_at text NOT NULL,
    released_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE TABLE node_fingerprints (
    node text NOT NULL,
    image text NOT NULL,
    fingerprint text NOT NULL,
    node_epoch bigint NOT NULL CHECK (node_epoch >= 0),
    observed_at text NOT NULL,
    PRIMARY KEY (node, image)
);
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN runs_workspaces bigint NOT NULL DEFAULT 0 CHECK (runs_workspaces IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN builds_goldens bigint NOT NULL DEFAULT 0 CHECK (builds_goldens IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN golden_store text NOT NULL DEFAULT '';
-- +billet:end
