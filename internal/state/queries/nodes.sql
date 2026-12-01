-- Registered hosts: the durable placement identity of one compute machine.
--
-- A NODE ROW OUTLIVES THE HOST'S CONNECTION. `live` is this control plane's
-- judgement and is cleared for the whole fleet whenever one starts, so nothing
-- here may read an absent or not-live host as a host that is gone. What removes
-- a machine from the set a drain expects to hear from is a decommission, and
-- `drained` is the column that records it.

-- name: ListRegisteredNodes :many
-- Every host the deployment has recorded, offline ones included.
SELECT name, provider, site, live,
       decommissioned_at, decommission_proven, decommission_actor
  FROM nodes
 ORDER BY name;

-- name: ListNodeWireVersions :many
-- What each host's registration said about its build, and what was negotiated.
--
-- highest_release is the newest release this host has EVER registered with, kept
-- beside node_release so a report can say a host is running something older than
-- it once did. It decides nothing: a rolled-back host is exactly that shape.
SELECT name, live, node_release, wire_min, wire_max, wire_version, epoch,
       node_digest, highest_release, decommissioned_at
  FROM nodes
 ORDER BY name;

-- name: ListNodeRegistrations :many
-- Every host's CURRENT registration: the process that made it and the fence it
-- holds, beside what it said it runs.
--
-- FROM THE REGISTRATIONS, NEVER FROM A ROLLOUT'S ROWS. A rollout row records the
-- epoch a host was DISPATCHED against, which is the epoch before the upgrade it
-- was told to make; what a report of the fleet's registrations answers is which
-- incarnation each host presents now and how many times it has registered, for a
-- reader that proves a node's receipt names the process the controller knows.
-- Offline hosts included: a row outlives the connection, and a reader compares
-- the incarnation, not the liveness.
SELECT name, live, epoch, incarnation, node_release, node_digest, highest_release
  FROM nodes
 ORDER BY name;

-- name: ReadNodeHighestRelease :one
-- The newest release one host has registered with, for the registration that is
-- about to decide whether this one is newer still.
--
-- sql.ErrNoRows means the host was never registered, which the caller reads as
-- "nothing recorded" rather than as an error.
SELECT highest_release FROM nodes WHERE name = @name;

-- name: ReadNodeLiveness :one
-- Whether the deployment can currently reach one host.
--
-- sql.ErrNoRows means the host was never registered, which the caller reports
-- differently from a host that is simply not answering.
SELECT live FROM nodes WHERE name = @name;

-- name: CountOutstandingLeasesOnNode :one
-- How many leases still charge capacity against one host.
--
-- COALESCE(node, target_node), the way the rest of this package attributes a
-- lease: an escrow AIMED at a machine has already committed that machine's room
-- whether or not a container has started.
--
-- AND EVERY WORKSPACE COMPUTE STILL CHARGED THERE (migration 86): a workspace's VMM
-- holds its host's room until it is proved gone, exactly as a lease's does.
SELECT CAST((SELECT COUNT(*) FROM leases
              WHERE COALESCE(node, target_node) = CAST(@node AS TEXT) AND phase NOT IN ('done','failed'))
          + (SELECT COUNT(*) FROM workspace_computes
              WHERE node = CAST(@node AS TEXT) AND phase NOT IN ('gone','refused')) AS BIGINT);

-- name: DecommissionNode :exec
-- Stop expecting one host to answer.
--
-- decommission_proven RECORDS WHETHER ANYTHING PROVED IT WAS IDLE, and a forced
-- exclusion writes 0 rather than being omitted: an exclusion that cannot be told
-- from a proof is the whole membership rule defeated. `drained = 1` is what both
-- placement queries and the floor arithmetic already read.
UPDATE nodes
   SET decommissioned_at = @decommissioned_at, decommission_proven = @decommission_proven,
       decommission_actor = @decommission_actor, drained = 1, live = 0
 WHERE name = @name;

-- name: ListPlaceableNodes :many
-- The hosts a lease may be placed on at all.
--
-- ORDERED BY NAME, because Go map iteration is not and this list decides
-- placement: an unordered candidate set makes the same fleet produce different
-- answers on different runs, which is untestable and unexplainable in a log.
--
-- ONE STATEMENT FOR BOTH READERS. eligibleNodes filters it down to a tier's
-- acceptable providers in Go and liveNodes takes the whole fleet, because a
-- floor belonging to one tier is held on the hosts THAT tier could use and the
-- asking tier may not share them -- so the two differ in what they do with the
-- rows, never in which rows exist.
--
-- `drained = 0` IS WHAT KEEPS A DRAINING HOST OUT. A decommission writes
-- drained = 1 and live = 0 together, and MarkNodeDraining writes drained = 1 on
-- a host that stays live, because its process still has running work to answer
-- for; a re-registration clears both. The two columns answer different questions:
-- can this host be reached, and does it take new work.
SELECT name, provider, site, total_vcpu, total_memory, ec2_shapes, wire_version, architectures
  FROM nodes
 WHERE live = 1 AND drained = 0
 ORDER BY name;

-- name: ListGuardedNodes :many
-- The placeable hosts whose memory guard holds their purchases to what they report
-- available (#754), with the process their registration named, which a reading must
-- come from. Its own statement, so a fleet with no guarded host reads no row more.
SELECT name, incarnation, memory_guard_min_available, memory_guard_max_full_centi
  FROM nodes
 WHERE live = 1 AND drained = 0 AND memory_guard_min_available > 0
 ORDER BY name;

-- name: ListContributingNodes :many
-- What every host the fleet still expects to answer contributes, offline ones
-- included: the hosts a deployment ceiling is sized for.
--
-- OFFLINE COUNTS, unlike ListPlaceableNodes, because the question is whether
-- the configured ceiling covers the fleet, and a host that is down for a
-- reboot comes back with its whole contribution. A decommissioned host does
-- not count, proven or not: it is out of the fleet until it registers again,
-- which clears decommissioned_at.
SELECT name, total_vcpu, total_memory
  FROM nodes
 WHERE decommissioned_at = ''
 ORDER BY name;

-- name: ReadNodeIncarnation :one
-- The process one host presented at its current registration, or '' for a host
-- that never presented one.
--
-- THE DURABLE NAME OF A PROCESS, which the epoch is not: the epoch moves on
-- every registration and the same process registers again after a
-- control-plane restart. A lease records this at Bind and on entry to custody
-- or teardown, so a report can say whether the process holding it is the one
-- the host runs now. sql.ErrNoRows means the host is not in the fleet.
SELECT incarnation FROM nodes WHERE name = @name;

-- name: ReadNodeEpoch :one
-- One host's registration fence.
--
-- A REGISTRATION BUMPS IT AND NOTHING ELSE DOES, so a value that has not moved
-- proves the answer is about the same incarnation the caller was talking to.
-- sql.ErrNoRows means the host is not in the fleet, which is not the same as a
-- host whose epoch has moved and must not be reported as one.
SELECT epoch FROM nodes WHERE name = @name;

-- name: ReadNodeSize :one
-- What one host says it has.
SELECT total_vcpu, total_memory FROM nodes WHERE name = @name;

-- name: ListRemoteCostNodes :many
-- Every host whose compute is bought rather than owned.
--
-- THE PROVIDER LIST IS A LITERAL AND IT IS PINNED. sqlc.slice() is not available
-- on SQLite, so this cannot take config.RemoteProviders() as a bound list --
-- and a literal that drifts from that function is a backend whose cost stops
-- being reported at all, which reads as a fleet that costs nothing.
-- TestTheRemoteProviderListMatchesTheQueries is what keeps the two the same.
SELECT name, provider, total_vcpu, total_memory, ec2_shapes
  FROM nodes
 WHERE provider IN ('ec2','codebuild')
 ORDER BY name;

-- name: ListOutstandingRemoteShapes :many
-- What each remote host currently has running, by the shape it was charged for.
--
-- THE SHAPE, NOT THE TIER REQUEST. A remote lease is charged for the instance
-- placement actually bought, so a cost report keyed on anything else understates
-- a fallback. Same pinned provider list as ListRemoteCostNodes.
SELECT COALESCE(l.node, l.target_node) AS node, l.instance_type,
       CAST(COUNT(*) AS BIGINT) AS outstanding
  FROM leases l
  JOIN nodes n ON n.name = COALESCE(l.node, l.target_node)
 WHERE n.provider IN ('ec2','codebuild') AND l.phase NOT IN ('done','failed')
 GROUP BY COALESCE(l.node, l.target_node), l.instance_type;

-- name: UsageByNode :many
-- Every host's committed capacity, keyed the way a lease is attributed, workspace
-- computes still charged included (migration 86): a capacity sum that read leases
-- alone would sell a running workspace's room.
SELECT c.node,
       CAST(COALESCE(SUM(c.vcpu), 0) AS BIGINT) AS vcpu,
       CAST(COALESCE(SUM(c.memory), 0) AS BIGINT) AS memory,
       CAST(COALESCE(SUM(c.macos_slot), 0) AS BIGINT) AS macos_slots
  FROM (SELECT COALESCE(node, target_node, '') AS node, vcpu, memory, macos_slot
          FROM leases WHERE phase NOT IN ('done','failed')
        UNION ALL
        SELECT node, vcpu, memory, 0 AS macos_slot
          FROM workspace_computes WHERE phase NOT IN ('gone','refused')) c
 GROUP BY c.node;

-- name: UsageByNodeAndTier :many
-- Every host's committed capacity, by tier, keyed the way a lease is
-- attributed, and how many leases each tier holds there.
--
-- BY TIER AS WELL AS BY HOST, for a deployment where a tier keeps a floor: a
-- purchase there needs both from the same open leases, what each host has left
-- and what each tier holds toward its floor (internal/alloc
-- fleet.floorLeases), and two aggregations were two passes over every open
-- lease inside the purchase's write transaction, a quarter of its time each
-- at 4,096 leases. Without a floor UsageByNode is cheaper: four tiers' rows
-- for every host cost the purchase more to read than the second pass saved
-- (2026-10-25).
--
-- A WORKSPACE COMPUTE IS A ROW OF TIER '', which no tier's floor counts: it is
-- charged to its host and to no tier (migration 86).
SELECT c.node,
       c.tier,
       CAST(COALESCE(SUM(c.vcpu), 0) AS BIGINT) AS vcpu,
       CAST(COALESCE(SUM(c.memory), 0) AS BIGINT) AS memory,
       CAST(COALESCE(SUM(c.macos_slot), 0) AS BIGINT) AS macos_slots,
       CAST(COUNT(*) AS BIGINT) AS leases
  FROM (SELECT COALESCE(node, target_node, '') AS node, tier, vcpu, memory, macos_slot
          FROM leases WHERE phase NOT IN ('done','failed')
        UNION ALL
        SELECT node, '' AS tier, vcpu, memory, 0 AS macos_slot
          FROM workspace_computes WHERE phase NOT IN ('gone','refused')) c
 GROUP BY c.node, c.tier;

-- name: ListLiveNodeNames :many
-- Every host still in contact, draining or not: where a lease counts toward
-- its tier's floor (CountOpenPerTierOnLiveHosts says why a draining one does).
SELECT name FROM nodes WHERE live = 1 ORDER BY name;

-- name: UsageOnNode :one
-- One host's committed capacity, workspace computes still charged included.
SELECT CAST(COALESCE(SUM(c.vcpu), 0) AS BIGINT) AS vcpu,
       CAST(COALESCE(SUM(c.memory), 0) AS BIGINT) AS memory,
       CAST(COUNT(*) AS BIGINT) AS leases
  FROM (SELECT vcpu, memory FROM leases
         WHERE phase NOT IN ('done','failed') AND COALESCE(node, target_node) = CAST(@node AS TEXT)
        UNION ALL
        SELECT vcpu, memory FROM workspace_computes
         WHERE phase NOT IN ('gone','refused') AND node = CAST(@node AS TEXT)) c;

-- name: ReadLeaseTargetSize :one
-- One lease's target host, its cost, and whether that host is reachable.
--
-- LEFT JOIN, because a target naming a host the ledger has never heard of is the
-- same situation as one it has forgotten: there is nowhere for that reservation
-- to go, and an inner join would report the lease as absent instead.
SELECT l.target_node, l.vcpu, l.memory, n.live
  FROM leases l LEFT JOIN nodes n ON n.name = l.target_node
 WHERE l.id = @id;

-- name: ReadNodeProvider :one
-- The backend one host reported at registration.
--
-- THE REGISTERED ONE, NEVER A CATALOGUE'S CLAIM. Placement asks whether a lease's
-- acceptable backends include what the machine itself said it runs; a firecracker
-- lease cannot run on a Tart host whatever the config says.
SELECT provider FROM nodes WHERE name = @name;

-- name: ReadNodeCapacity :one
-- What one host has, and the shapes it can buy.
SELECT total_vcpu, total_memory, ec2_shapes FROM nodes WHERE name = @name;

-- name: ReadNodeRegistration :one
-- The facts a re-registration has to be checked against.
SELECT provider, site, ec2_shapes, codebuild_fleet, architectures FROM nodes WHERE name = @name;

-- name: ListCodeBuildRegistrationPaths :many
-- Every codebuild host and the Parameter Store path it stages registrations under.
--
-- DECOMMISSIONED HOSTS INCLUDED, deliberately. The control plane sweeps these paths
-- for registrations a dead node never removed, and a host that has been taken out
-- of the fleet is exactly the one with nobody left to clean up after it. Rows with
-- an empty path are included too: a host that registered before it could name its
-- path is one `billet status` has to NAME as unswept rather than count as clean.
--
-- The provider is a parameter rather than a literal, so there is no second
-- spelling of the backend name to drift.
SELECT name, codebuild_region, codebuild_jit_path, decommissioned_at
  FROM nodes
 WHERE provider = @provider
 ORDER BY name;

-- name: CountLiveWorkOnNode :one
-- How much work on one host would be invalidated by a placement change.
--
-- STRICTER THAN CountOutstandingLeasesOnNode: an escrow that has already expired
-- holds no compute and is about to be reaped, so it must not block a host from
-- correcting its own registration -- but anything past `launching` has compute
-- behind it whatever its TTL says.
--
-- A WORKSPACE COMPUTE STILL CHARGED IS LIVE WORK whatever its phase: it has no TTL to
-- expire, and a placed one is about to be launched (migration 86).
SELECT CAST((SELECT COUNT(*) FROM leases
              WHERE COALESCE(node, target_node) = CAST(@node AS TEXT)
                AND phase NOT IN ('done','failed')
                AND (phase IN ('launching','online','busy','custody','teardown','quarantine')
                     OR expires_at > @now))
          + (SELECT COUNT(*) FROM workspace_computes
              WHERE node = CAST(@node AS TEXT) AND phase NOT IN ('gone','refused')) AS BIGINT);

-- name: FleetClaimHolder :one
-- Another host that still claims one reserved CodeBuild fleet.
--
-- A RESERVED FLEET IS ONE SHARED POOL, so two nodes naming it each register its
-- whole capacity and the deployment promises GitHub more concurrent jobs than AWS
-- will run. Only the control plane can see that, because the two config files are
-- on two machines.
--
-- WHAT RELEASES A CLAIM IS decommission_proven = 1, NOT LIVENESS AND NOT AN
-- EXCLUSION. Liveness says nothing about remote compute -- a control plane start
-- marks every host not-live while its builds keep running -- and `--force`
-- records decommission_proven = 0 precisely because nothing could be asked. The
-- ordinary replacement needs none of this because it reuses the node NAME, which
-- the `name <> @name` clause excludes.
SELECT name FROM nodes
 WHERE codebuild_fleet = @fleet AND name <> @name
   AND (decommissioned_at = '' OR decommission_proven = 0)
 ORDER BY name
 LIMIT 1;

-- name: UpsertNodeRegistration :one
-- Register a host, or re-register one, and return its new fence.
--
-- THE EPOCH ALWAYS MOVES, which is what makes it the fleet's one causal signal: a
-- registration is the only thing that bumps it, so a value that has not changed
-- proves an answer is about the same incarnation.
--
-- A HOST THAT COMES BACK IS A MEMBER AGAIN. A decommission is a person asserting
-- a machine is gone; the machine registering is that assertion being contradicted
-- by the machine itself, and an exclusion nobody remembers would hide a live host
-- from every later drain forever. `drained` is cleared with it, because that is
-- the column placement and the floor arithmetic read.
--
-- EXCEPT A POOL HOST BEING RELEASED (ADR-030): a release asked for, or sealed, is the
-- control plane's own one-way decision, not an assertion the machine can contradict,
-- and a registration that was in flight when the seal committed would otherwise put
-- a host the source is about to take back into placement.
INSERT INTO nodes
   (name, provider, site, total_vcpu, total_memory, ec2_shapes, last_seen_at, live,
    node_release, wire_min, wire_max, wire_version, node_digest, codebuild_fleet,
    codebuild_jit_path, codebuild_region, incarnation, highest_release, architectures,
    memory_guard_min_available, memory_guard_max_full_centi, epoch, drained)
VALUES (@name, @provider, @site, @total_vcpu, @total_memory, @ec2_shapes, @last_seen_at, 1,
        @node_release, @wire_min, @wire_max, @wire_version, @node_digest,
        @codebuild_fleet, @codebuild_jit_path, @codebuild_region, @incarnation,
        @highest_release, @architectures, @memory_guard_min_available, @memory_guard_max_full_centi, 1,
        CASE WHEN EXISTS (
            SELECT 1 FROM pool_orders p
             WHERE (p.node_name = @name OR 'pool-' || p.order_id = @name)
               AND (p.release_requested_at != '' OR p.state IN ('sealed', 'released', 'gone'))) THEN 1 ELSE 0 END)
ON CONFLICT (name) DO UPDATE SET
   provider     = excluded.provider,
   site         = excluded.site,
   total_vcpu   = excluded.total_vcpu,
   total_memory = excluded.total_memory,
   ec2_shapes   = excluded.ec2_shapes,
   last_seen_at = excluded.last_seen_at,
   live         = 1,
   node_release = excluded.node_release,
   wire_min     = excluded.wire_min,
   wire_max     = excluded.wire_max,
   wire_version = excluded.wire_version,
   node_digest  = excluded.node_digest,
   codebuild_fleet = excluded.codebuild_fleet,
   codebuild_jit_path = excluded.codebuild_jit_path,
   codebuild_region   = excluded.codebuild_region,
   incarnation  = excluded.incarnation,
   highest_release = excluded.highest_release,
   architectures   = excluded.architectures,
   memory_guard_min_available  = excluded.memory_guard_min_available,
   memory_guard_max_full_centi = excluded.memory_guard_max_full_centi,
   epoch        = nodes.epoch + 1,
   decommissioned_at   = '',
   decommission_proven = 0,
   decommission_actor  = '',
   drained             = CASE WHEN EXISTS (
       SELECT 1 FROM pool_orders p
        WHERE (p.node_name = excluded.name OR 'pool-' || p.order_id = excluded.name)
          AND (p.release_requested_at != '' OR p.state IN ('sealed', 'released', 'gone'))) THEN 1 ELSE 0 END
RETURNING epoch;

-- name: MarkNodeNotLive :exec
-- Record that the control plane has given up on one host.
--
-- FENCED ON THE EPOCH. Registration commits to the ledger BEFORE it takes the
-- plane's mutex, and expiry holds that mutex while dropping the old entry -- so a
-- host that restarts quickly could commit its new registration and then be marked
-- dead by the expiry of the incarnation it replaced. A no-op once the epoch has
-- moved, which is the point.
UPDATE nodes SET live = 0 WHERE name = @name AND epoch = @epoch;

-- name: WithdrawNode :execrows
-- Record that one host said it is leaving, and take it out of placement.
--
-- FENCED ON THE EPOCH AND THE INCARNATION, and both are needed. The epoch is the
-- registration fence -- a withdrawal that arrives after the host has registered
-- again matches nothing -- and the incarnation is the durable name of the
-- PROCESS, so a superseded process that still holds the certificate cannot take
-- its replacement out of the fleet. Zero rows is the caller's answer that the
-- fence moved.
--
-- ONLY `live`. A withdrawal is not a decommission (drained, decommissioned_at
-- and the proof columns are untouched), releases no lease, and leaves the
-- host's inventory and barrier run alone -- the next registration discards
-- those, exactly as it does after silence. What changes is that ListPlaceableNodes
-- stops offering the host at once instead of after the silence window.
UPDATE nodes SET live = 0
 WHERE name = @name AND epoch = @epoch AND incarnation = @incarnation;

-- name: MarkNodeDraining :execrows
-- Record that one host's process refused new work because it is draining, and
-- take it out of placement while it drains.
--
-- `drained`, NOT `live`: the process is still polling, still answering the
-- destroys and completions its running work needs, and must stay live for them.
-- ListPlaceableNodes reads both columns, and the next registration (the host's
-- process after its restart) clears `drained` as it always has. Fenced on the
-- epoch and the incarnation exactly as WithdrawNode is, so a superseded process
-- cannot take its replacement out of placement. Zero rows is the fence moving.
UPDATE nodes SET drained = 1
 WHERE name = @name AND epoch = @epoch AND incarnation = @incarnation;

-- name: PoolHostReleased :one
-- Whether a node's pool order is sealed, released or gone (ADR-030): its host is being
-- taken back or was, and a registration under it is refused in the registration's own
-- transaction, so one in flight when the seal or a forced close committed cannot put the
-- node back into the fleet. Its derived name counts, linked or not. A host whose release
-- is only asked for still registers, held out of placement, so it can be drained.
SELECT EXISTS(SELECT 1 FROM pool_orders p
               WHERE (p.node_name = @name OR 'pool-' || p.order_id = @name)
                 AND p.state IN ('sealed', 'released', 'gone'));

-- name: UndoPoolRetirement :execrows
-- A sealed pool host's node listed compute since its seal retired it (ADR-030): the
-- retirement the seal recorded is undone, so `billet drain` expects the node again and
-- waits on it rather than counting it proved idle. Only the seal's own (@actor); a
-- decommission a person recorded stays theirs.
UPDATE nodes SET decommissioned_at = '', decommission_proven = 0, decommission_actor = ''
 WHERE name = @name AND decommission_actor = @actor;

-- name: HandOverPoolRetirement :exec
-- A closed order's node keeps the proved retirement its seal recorded, under the closing
-- actor (@closing_actor), so compute listed after the order closed can no longer undo
-- it: the order is terminal and runs no closing transaction again. Only the seal's own
-- (@seal_actor); a person's decommission stays as they recorded it.
UPDATE nodes SET decommission_actor = @closing_actor
 WHERE name = @name AND decommission_actor = @seal_actor;

-- name: MarkNodeDrainedForRelease :exec
-- Take a pool host out of placement for its release: unfenced, because the decision is
-- the control plane's and holds for every incarnation, which the registration upsert
-- keeps while the release stands.
UPDATE nodes SET drained = 1 WHERE name = @name;

-- name: ReadNodeReleaseFacts :one
-- What a pool host's release proof reads of its node: its current epoch and launch-dispatch
-- generation, which a clearance run must have been taken under, whether a person
-- decommissioned it on the compute barrier's proof, and its last inventory, which is null
-- when it never reported one; an inventory of the current epoch reporting compute
-- outweighs the decommission.
SELECT n.epoch, n.dispatch_generation, n.decommission_proven, i.node_epoch, i.running
  FROM nodes n
  LEFT JOIN node_inventory i ON i.node = n.name
 WHERE n.name = @name;

-- name: CountNodeHoldings :one
-- What still holds a host, by lease phase: every outstanding lease, and of them the
-- quarantined ones and those in custody. COALESCE(node, target_node), as everywhere
-- here: an escrow aimed at a host has committed its room. Every workspace compute
-- still charged there is outstanding too, and counted on its own, because only an
-- explicit request ends one (migration 86).
SELECT CAST(COUNT(*) AS BIGINT) AS outstanding,
       CAST(COALESCE(SUM(CASE WHEN c.phase = 'quarantine' THEN 1 ELSE 0 END), 0) AS BIGINT) AS quarantine,
       CAST(COALESCE(SUM(CASE WHEN c.phase = 'custody' THEN 1 ELSE 0 END), 0) AS BIGINT) AS custody,
       CAST(COALESCE(SUM(c.workspace), 0) AS BIGINT) AS workspaces
  FROM (SELECT phase, 0 AS workspace FROM leases
         WHERE COALESCE(node, target_node) = CAST(@node AS TEXT) AND phase NOT IN ('done','failed')
        UNION ALL
        SELECT phase, 1 AS workspace FROM workspace_computes
         WHERE node = CAST(@node AS TEXT) AND phase NOT IN ('gone','refused')) c;

-- name: ForgetEveryNode :exec
-- Mark the whole fleet unreachable, which is what a control-plane start knows.
--
-- IT REMOVES NOTHING. A node row is the durable placement identity of a machine,
-- and a plane that has just started has no judgement about any host -- not that
-- the host is gone.
UPDATE nodes SET live = 0;

-- name: DeleteEveryNodeInventory :exec
-- And forget what they last said they were running.
--
-- A REPORT RECEIVED BY A PREVIOUS PROCESS SAYS NOTHING ABOUT NOW, and the node
-- epoch does NOT move on a plane restart -- so without this the record would
-- survive with a matching epoch and read as current to everything that consults
-- it.
DELETE FROM node_inventory;

-- name: ListMemoryNotYetSeen :many
-- Every open lease and workspace compute a host's memory reading may not have seen
-- (#754): one not launched yet, whose guest has touched nothing however long ago it
-- was bought, or one bought or launched after @since, which the allocator narrows to
-- each guarded host's own reading. A LEASE'S LAUNCHING IS NOT "NOT LAUNCHED": a pool
-- runner's lease stays in launching through its whole job, so a launched lease is
-- judged by when it launched, never by its phase. A workspace compute has a phase of
-- its own for running, so its launching is pending until it runs. One statement for the whole fleet, inside the
-- purchase's transaction, never one per host. Text order is time order, because
-- every created_at and launched_at is written in one fixed-width UTC layout, and an
-- empty launched_at sorts before every time.
SELECT COALESCE(l.node, l.target_node, '') AS host, l.memory, l.created_at, l.launched_at,
       CAST(CASE WHEN l.phase IN ('capacity','assigned') THEN 1 ELSE 0 END AS BIGINT) AS pending
  FROM leases l
 WHERE l.phase NOT IN ('done','failed')
   AND (l.phase IN ('capacity','assigned') OR l.created_at > @since OR l.launched_at > @since)
UNION ALL
SELECT w.node AS host, w.memory, w.created_at, w.launched_at,
       CAST(CASE WHEN w.phase IN ('placed','launching') THEN 1 ELSE 0 END AS BIGINT) AS pending
  FROM workspace_computes w
 WHERE w.phase NOT IN ('gone','refused')
   AND (w.phase IN ('placed','launching') OR w.created_at > @since OR w.launched_at > @since);
