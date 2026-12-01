-- migration 96: workspace_destroy_proofs
--
-- WHAT A DESTROYED WORKSPACE'S STORAGE WAS SETTLED ON (#1085). A destroy ends a
-- workspace only once its checkout is gone, and until now the only proof was a host of
-- its store discarding it: a workspace none of whose VMMs was ever handed to a host
-- waited for a discard of a checkout that cannot exist, and one whose store's only host
-- was decommissioned waited for ever. Each settlement is now a proof the ledger reads
-- in the transaction that records it, and keeps:
--
-- workspace_dispatches records, once and never again, that a start of a workspace's VMM
-- was handed to a host (written where a compute becomes launching). A start a later
-- attempt answered unattempted clears the compute's launched_at, but an earlier attempt
-- whose answer was lost may have claimed the checkout, so only this row, which nothing
-- clears, proves that nothing was ever dispatched. store_checked says the start went
-- only to a node that claims a checkout in the store its start names (wire 62), so the
-- checkout is in the store the ledger records; zero is a start that may have claimed it
-- elsewhere, which a store's loss never settles. Every workspace that exists before
-- this migration is recorded dispatched and unchecked, since nothing tells which were.
--
-- lost_workspace_stores is an operator's acknowledgement that a store is gone for good,
-- with who, when and why: a log, not a flag. A registration naming the store ends its
-- open row in the registration's own transaction, so an acknowledgement about an
-- earlier state never settles a checkout made since the store came back.
--
-- workspace_destroy_proofs is the proof each destroy was settled on: discarded by a host
-- of its store, never dispatched, or its store acknowledged lost (naming the
-- acknowledgement), which is never shown as destroyed.
-- +billet:statement
CREATE TABLE workspace_dispatches (
    workspace_id TEXT PRIMARY KEY NOT NULL,
    first_at TEXT NOT NULL,
    store_checked INTEGER NOT NULL DEFAULT 0 CHECK (store_checked IN (0, 1))
) STRICT
-- +billet:end

-- +billet:statement
INSERT INTO workspace_dispatches (workspace_id, first_at) SELECT id, created_at FROM workspaces
-- +billet:end

-- +billet:statement
CREATE TABLE lost_workspace_stores (
    id TEXT PRIMARY KEY NOT NULL,
    store_id TEXT NOT NULL,
    reason TEXT NOT NULL,
    acknowledged_by TEXT NOT NULL,
    acknowledged_at TEXT NOT NULL,
    ended_at TEXT NOT NULL DEFAULT '',
    ended_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX lost_workspace_stores_open_idx ON lost_workspace_stores(store_id) WHERE ended_at = ''
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_destroy_proofs (
    workspace_id TEXT PRIMARY KEY NOT NULL,
    proof TEXT NOT NULL,
    lost_store TEXT NOT NULL DEFAULT '',
    recorded_at TEXT NOT NULL
) STRICT
-- +billet:end
