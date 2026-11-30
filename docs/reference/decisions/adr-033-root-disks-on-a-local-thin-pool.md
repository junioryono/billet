# ADR-033: Root disks on a node-local thin pool, on a drive of their own

Accepted, 2026-11-29. Issue #710.

## Context

A Firecracker job's root disk is an RBD clone of the tier's golden in the cache pool, written by one guest on one node and deleted when the job ends. Nothing reads it from another node, nothing publishes it, and nothing needs it to survive the host. Every byte written to it still goes through Ceph, on the OSDs that serve the caches and hold the `.cache-index` lock.

Measured on the reference node on 2026-11-29 (#949, #710):
- **Who writes:** root disks were 97.6% and 99.7% of the cache pool's client writes in two `rbd perf image iostat` windows. Cache writers were the rest; generations wrote nothing.
- **How much:** the cache pool took about 15.0 TB of client writes a day, and its two OSD drives about 14.4 TB between them, so BlueStore adds next to nothing (the pool keeps one copy).
- **What it costs:** the OSD drives, 4 TB consumer NVMe rated for 2,400 TBW, read 42% and 45% worn. Jobs that failed with no recorded reason carried heavy full-IO stalls during their leases (#956), and the cache index's lock waits behind the same writeback (#711).

A `dm-thin` volume on local storage, with the read-only golden as its external origin, keeps those writes on the node: unchanged blocks are read from the golden, and changed ones are written locally and vanish with the volume. The kernel documents the use (VM hosts running guests on thin volumes over a base image on another device). On 2026-11-04 a test on loop devices on the reference node proved the semantics (two volumes over one origin, a write changing only its own volume, a delete returning its blocks) and measured 73 ms to create a volume and 37 ms to delete one, against 0.7 s p50 and 4.3 s p90 for today's `rbd clone`.

Prior art: Blacksmith reported the same pressure from a Ceph clone per job and moved its persistent disks to a per-VM proxy over local NVMe that destages to Ceph ([KVM Forum 2026](https://pretalx.com/kvm-forum-2026/talk/LVJBQ7/), recorded in [upstream references](../upstream-references.md)); a root disk persists nothing, so it needs no destage, and the kernel's thin target is enough.

ADR-003 declined to run two snapshot implementations side by side for the same job. This reopens that rule for root disks alone, on the ground that they use nothing Ceph provides: not replication, not cross-node reads, not publication.

## Decision

**A node may put its guests' root disks on a thin pool it owns, on a drive dedicated to it.** The pool is the node's, configured by device paths under `node.firecracker`, and activated by the node at start from a metadata device and a data device. A node without it keeps today's RBD clones, so the change is per node and off by default.

**On a drive of its own, never the host's system disks or an OSD.** Measured, a pool on the reference node's RAID1 system mirror would write about 14.7 TB a day to each system drive, twice what each OSD drive takes today, on the disks the host boots from; one on an OSD drive halves the cache pool. A dedicated drive takes the writes off both, and when it wears out it costs the jobs running on it and nothing else.

**What makes a drive dedicated is proved on the host, at the node's start and in `billet check`, never in config validation**, which runs on machines that are not the host. Absence of a mount or a RAID or LVM membership is not proof: a raw BlueStore OSD has none of those, and neither does a spare partition on the system drive. So the node resolves each pool device to its whole physical disk through sysfs and refuses unless every partition of that disk, and the disk itself, is either billet's pool or carries no signature at all (no filesystem, RAID, LVM or BlueStore label, read by `blkid` on each), nothing holds it (`holders/`), and no Ceph OSD names it. Making a pool is a command of its own, `billet node thin-pool init`, run by a person or the host role, which refuses anything but a whole disk that passes those checks and writes billet's label beside the pool's metadata; a node's start only activates a pool that carries that label, and is never what initialises one, because initialising erases the drive.

**The golden stays on Ceph, read through an origin clone the node owns.** A generation's snapshot mapped directly is no child of it, and billet's image reaping removes old generations' snapshots without asking what reads them (`internal/store/ceph/reap.go`), because with clone v2 a removed snapshot's data stays readable to every clone child, which goes on reading it from the trash. A direct mapping has no such standing, so a running guest's origin could go under it. Each node therefore makes one RBD clone of each generation it boots from, maps it read-only as the external origin of every thin volume over that generation, and removes it when no volume reads it. An origin is named for the deployment and the node with a random suffix, so no name is ever made twice, and the generation it holds is recorded on the image and in the node's volume registry; a device is proved to be that origin by the image's id against the kernel's own record of it, held open until the thin volume holds it (`ceph.CreateOrigin`, `ceph.MapOrigin`). The clone is such a child, so its data stays readable after the reap removes the named snapshot, exactly as today's per-job clones keep reading theirs; the orphan sweeps learn the origin's name so they neither take a live one nor keep a dead one. Reads of unchanged blocks still reach Ceph; a local copy of the golden is a later decision with its own cost (distributing images to nodes).

**A full pool is kept from happening, and a pool that fills is a disruption.** The pool runs with `error_if_no_space`, so its I/O fails rather than queues, but with Sync and Unsafe drives a guest's write is acknowledged from the host's page cache, and the failure surfaces later in the host's writeback, where it changes nothing the guest sees (`golden.go` records the same hazard for capture). So what decides a job is billet, not the guest: the node refuses new launches while the pool's data or metadata is past a fill threshold, reports the fill to `billet check` and a metric, and when the pool reports having run out of space, the node stops every guest with a volume on it, because a guest that does not know its writes were lost can go on to report success, and records each lease disrupted under a cause of its own (writes lost to a full root pool). ADR-029's closed list of re-run causes (`alloc.RerunCauses`) and its candidate queries gain that cause in the same change, since the compute was taken from under the job by something other than the job. A cache whose writeback failed is already refused publication on the same ground (`WritesLost`).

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

Built (#710): while the pool is out of space, read-only or failed, the root disk marks every volume on it in the node's registry, durably, until the volume is discarded; the Firecracker provider's interruption source names each guest whose volume is marked, with `billet:root-pool-full`, again every 30 seconds while it still runs; the node records it and tears the guest down; a launch whose root disk is larger than the pool's free data is refused; and the ledger's `root-pool-full` token joins the re-run causes ([ADR-029's amendment](adr-029-rerunning-disrupted-jobs.md#amendment-2026-11-30-a-full-root-pool-is-a-cause)).
