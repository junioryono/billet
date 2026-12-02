-- migration 109: workspace compute homes
--
-- A CEPHFS HOME'S KEY IS OWED ITS REVOCATION, AND THE LEDGER HOLDS THE DEBT (#1157,
-- #1214). The control plane provisions each workspace owner's CephFS home and authorizes
-- a cephx key for each workspace compute that mounts it; a node holds that key only to
-- hand it to its guest, and nothing a node does or fails to do revokes it. This row is
-- the obligation, written before the key is authorized, so no key exists that no row
-- names: one per compute and per place the key may have been given, the place being the
-- cluster by its fsid, the volume and the group (ceph.Homes.WhereOf), which a revocation
-- is proved at and nowhere else.
--
-- A ROW IS REVOKED ONLY ON ITS COMPUTE'S PROOF. The control plane revokes an owed key
-- once its compute is gone or refused (workspace_computes' phase, on a teardown's
-- confirmation, two absences, an operator's assertion for a decommissioned host, or a
-- start that proved nothing began), never on a timer, and records it revoked once the
-- key's absence is proved. A revocation whose place the control plane cannot reach now
-- is could-not-tell, and the row stays owed. An EFS home has no row: its credential
-- cannot be revoked one session at a time and lapses within its hour.
--
-- owner_org and owner_user are the owner by GitHub's ids, and entity the cephx name the key
-- was authorized under (ceph.Homes.Entity), recorded so a revocation proves the absence of
-- that name and refuses to answer for any other derived since. A compute from before
-- this migration has no row and is taken as given no key: credential homes were turned
-- on nowhere before it.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_compute_homes (
    compute_id TEXT NOT NULL CHECK (length(compute_id) > 0),
    place TEXT NOT NULL CHECK (length(place) > 0),
    workspace_id TEXT NOT NULL DEFAULT '',
    backend TEXT NOT NULL CHECK (backend = 'cephfs'),
    owner_org INTEGER NOT NULL CHECK (owner_org > 0),
    owner_user INTEGER NOT NULL CHECK (owner_user > 0),
    entity TEXT NOT NULL CHECK (length(entity) > 0),
    state TEXT NOT NULL CHECK (state IN ('owed', 'revoked')),
    recorded_at TEXT NOT NULL,
    revoked_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (compute_id, place)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_compute_homes_owed_idx ON workspace_compute_homes(compute_id)
    WHERE state = 'owed'
-- +billet:end
