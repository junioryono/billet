-- A workspace compute's CephFS home key, owed its revocation (migration 110, #1157,
-- #1214): written before the control plane authorizes the key, and revoked only once
-- the compute is proved gone.

-- name: InsertComputeHome :exec
-- Records that a compute's key to its owner's home may be given at a place. A row
-- already there is kept as it is: an obligation is never written back to owed once it
-- was revoked, nor its owner changed.
INSERT INTO workspace_compute_homes (compute_id, place, workspace_id, backend, owner_org, owner_user, entity,
                                     state, recorded_at)
VALUES (@compute_id, @place, @workspace_id, @backend, @owner_org, @owner_user, @entity, 'owed', @recorded_at)
ON CONFLICT (compute_id, place) DO NOTHING;

-- name: ListComputeHomes :many
-- Every place a compute's key was recorded as may be given, owed or revoked.
SELECT compute_id, place, workspace_id, backend, owner_org, owner_user, entity, state, recorded_at, revoked_at
  FROM workspace_compute_homes
 WHERE compute_id = @compute_id
 ORDER BY place;

-- name: ListOwedClosedComputeHomes :many
-- Every key still owed its revocation whose compute is proved gone: gone or refused,
-- which a compute reaches only on a proof. A key whose compute the ledger does not hold
-- is not listed: nothing proves that compute gone.
SELECT h.compute_id, h.place, h.workspace_id, h.backend, h.owner_org, h.owner_user, h.entity, h.state,
       h.recorded_at, h.revoked_at
  FROM workspace_compute_homes h
  JOIN workspace_computes c ON c.id = h.compute_id
 WHERE h.state = 'owed' AND c.phase IN ('gone', 'refused')
 ORDER BY h.recorded_at, h.compute_id, h.place;

-- name: CountOwedComputeHomes :one
-- How many keys are still owed their revocation, whatever their compute's phase: what
-- `billet check` says on the control plane's host.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM workspace_compute_homes
 WHERE state = 'owed';

-- name: MarkComputeHomeRevoked :execrows
-- Records a key proved revoked at its place. Only an owed row moves, so a second proof
-- changes nothing.
UPDATE workspace_compute_homes
   SET state = 'revoked', revoked_at = @revoked_at
 WHERE compute_id = @compute_id AND place = @place AND state = 'owed';
