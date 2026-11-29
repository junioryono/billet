# ADR-033: Root disks on a node-local thin pool, on a drive of their own

Accepted, 2026-11-29. Issue #710.

## Context

A Firecracker job's root disk is an RBD clone of the tier's golden in the cache pool, written by one guest on one node and deleted when the job ends. Nothing reads it from another node, nothing publishes it, and nothing needs it to survive the host. Every byte written to it still goes through Ceph, on the OSDs that serve the caches and hold the `.cache-index` lock.

Measured on the reference node on 2026-11-29 (#949, #710):
- **Who writes:** root disks were 97.6% and 99.7% of the cache pool's client writes in two `rbd perf image iostat` windows. Cache writers were the rest; generations wrote nothing.
- **How much:** the cache pool took about 15.0 TB of client writes a day, and its two OSD drives about 14.4 TB between them, so BlueStore adds next to nothing (the pool keeps one copy).
- **What it costs:** the OSD drives, 4 TB consumer NVMe rated for 2,400 TBW, read 42% and 45% worn. Jobs that failed with no recorded reason carried heavy full-IO stalls during their leases (#956), and the cache index's lock waits behind the same writeback (#711).

A `dm-thin` volume on local storage, with the read-only golden as its external origin, keeps those writes on the node: unchanged blocks are read from the golden, and changed ones are written locally and vanish with the volume. The kernel documents the use (VM hosts running guests on thin volumes over a base image on another device). On 2026-11-04 a test on loop devices on the reference node proved the semantics (two volumes over one origin, a write changing only its own volume, a delete returning its blocks) and measured 73 ms to create a volume and 37 ms to delete one, against 0.7 s p50 and 4.3 s p90 for today's `rbd clone`.

ADR-003 declined to run two snapshot implementations side by side for the same job. This reopens that rule for root disks alone, on the ground that they use nothing Ceph provides: not replication, not cross-node reads, not publication.

## Decision

**A node may put its guests' root disks on a thin pool it owns, on a drive dedicated to it.** The pool is the node's, configured by device paths under `node.firecracker`, and activated by the node at start from a metadata device and a data device. A node without it keeps today's RBD clones, so the change is per node and off by default.

**On a drive of its own, never the host's system disks or an OSD.** Measured, a pool on the reference node's RAID1 system mirror would write about 14.7 TB a day to each system drive, twice what each OSD drive takes today, on the disks the host boots from; one on an OSD drive halves the cache pool. A dedicated drive takes the writes off both, and when it wears out it costs the jobs running on it and nothing else. Config refuses a pool device that holds a mounted filesystem or belongs to a RAID array or an LVM physical volume, so a mistyped path cannot reach either.

**The golden stays on Ceph, as the pool's read-only external origin.** Each generation a node boots from is mapped read-only once and shared by every thin volume over it, and unmapped when no volume reads it. Reads of unchanged blocks still reach Ceph; a local copy of the golden is a later decision with its own cost (distributing images to nodes).

**The pool fails a write rather than hanging it.** It runs with `error_if_no_space`, so a full pool fails the job that hit it, and `billet check` and a metric report its fill against a threshold before that.

**A thin volume is accounted for like a clone.** A volume's thin id and the lease it belongs to are recorded under `node.state_dir` before the volume is created, so a node that restarts finds and reclaims every volume no guest owns, and `DiscardRoot` removes and deletes the volume, which needs no purge afterwards. A pool that cannot be activated refuses launches; it is never re-initialised by a start, because initialising erases it.

**A tier that captures a golden from a running guest keeps RBD clones.** ADR-017's capture publishes a root disk to Ceph, so config refuses a snapshot-capturing tier on a node whose root disks are on a thin pool, until a copy-back path exists.

## Rejected

- **The system mirror, or the host's root filesystem as loop files.** Twice the per-drive wear of today, on the disks that hold the operating system.
- **An OSD drive.** It halves a cache pool already running at its pressure-eviction fill (#798).
- **Leaning on the page cache instead of a drive.** With Sync and Unsafe drives a guest's writes land in host memory first, and a volume deleted before writeback would drop them, but how much that absorbs is unmeasured, the dirty-page settings it relies on are host-wide, and memory is already what bounds a host's sales (#758). It stays an option to measure, not the plan.
- **A write-back storage proxy (#707).** It destages to Ceph, which a disk nothing publishes has no reason to reach.

## Consequences

- Root-disk writes leave the OSDs, which leaves them the caches; their wear and the IO stalls under jobs should fall by the root disks' share. #709's record is the before-and-after.
- A node has a second storage implementation to keep correct: its pool's activation, its recovery after a crash, and its fill.
- The drive is a consumable. Its wear is watched like the OSDs' (#949), and its replacement is a node drain.
