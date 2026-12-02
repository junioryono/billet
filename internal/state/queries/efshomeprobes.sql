-- EFS home probes (migration 109, #1184): each node's last answer to whether its tunnel
-- reaches the EFS homes, one row a node, every mount target's outcome packed in it.

-- name: UpsertEFSHomeProbe :exec
-- Records a node's answer, replacing the one before it.
INSERT INTO efs_home_probes (node, file_system_id, outcomes, probed_at)
VALUES (@node, @file_system_id, @outcomes, @probed_at)
ON CONFLICT (node)
DO UPDATE SET file_system_id = excluded.file_system_id, outcomes = excluded.outcomes,
              probed_at = excluded.probed_at;

-- name: ListEFSHomeProbes :many
-- Every node's last answer, by node.
SELECT node, file_system_id, outcomes, probed_at
  FROM efs_home_probes
 ORDER BY node;
