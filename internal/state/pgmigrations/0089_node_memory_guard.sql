-- migration 89: node_memory_guard
--
-- WHAT A NODE'S MEMORY GUARD HOLDS ITS PURCHASES TO (#754), as the node said at
-- its last registration: the memory its host must keep available after a
-- purchase, in bytes, and the memory pressure (`full avg10`) above which it buys
-- nothing, in hundredths of a percent. Its readings are not here: the plane keeps
-- them in memory, and a guarded host with no recent one has no memory to sell.
--
-- DURABLE SO A GUARDED HOST IS NEVER READ AS AN UNGUARDED ONE. After a controller
-- restart, or before a node's first reading, the plane has none; these columns are
-- what say the host is guarded, so that absence refuses rather than buys.
--
-- ZERO IS "NOT GUARDED": every row from before this migration, every node
-- registered over a wire before VersionMemoryGuard, and every node whose
-- configuration has no node.memory_guard. A guarded node's minimum is never zero.
--
-- leases.launched_at is when a lease first entered launching, on billet's clock,
-- written once by the update that moves it and kept through custody and teardown:
-- a reading taken before a guest launched has not seen the memory it touches, so
-- the lease counts against it until a reading postdates the launch. Empty for a
-- lease that has not launched, and for every lease from before this migration.
--
-- workspace_computes.running_at is when a compute turned running, written once by
-- the move: a workspace's launching is stamped before its start is sent, so the
-- running stamp is what says its guest exists. Empty until then, and for every
-- compute from before this migration.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN memory_guard_min_available bigint NOT NULL DEFAULT 0 CHECK (memory_guard_min_available >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN memory_guard_max_full_centi bigint NOT NULL DEFAULT 0 CHECK (memory_guard_max_full_centi >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN launched_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_computes ADD COLUMN running_at text NOT NULL DEFAULT '';
-- +billet:end
