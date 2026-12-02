-- EFS home probes (migration 109, #1184): each node's last answer to whether its tunnel
-- reaches the EFS homes, one row a node, every mount target's outcome packed in it.

-- name: UpsertEFSHomeProbe :execrows
-- Records a node's answer, replacing the one before it, only while the process that
-- answered is the one the node presents: an answer that arrives after the node registered
-- again writes nothing.
INSERT INTO efs_home_probes (node, incarnation, file_system_id, outcomes, probed_at)
SELECT @node, @incarnation, @file_system_id, @outcomes, @probed_at
 WHERE EXISTS (SELECT 1 FROM nodes WHERE name = @node AND incarnation = @incarnation)
ON CONFLICT (node)
DO UPDATE SET incarnation = excluded.incarnation, file_system_id = excluded.file_system_id,
              outcomes = excluded.outcomes, probed_at = excluded.probed_at;

-- name: ListEFSHomeProbes :many
-- Every node's last answer, by node, of the process it presents now: an answer of an
-- earlier process says nothing about the node now.
SELECT p.node, p.file_system_id, p.outcomes, p.probed_at
  FROM efs_home_probes p JOIN nodes n ON n.name = p.node AND n.incarnation = p.incarnation
 ORDER BY p.node;
