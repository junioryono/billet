# A node's root pool

A Firecracker node can keep its jobs' root disks on a dm-thin pool on a drive of its own, instead of an RBD clone per job in the site's Ceph cache pool ([ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)). A job's root disk is nearly all of what it writes and none of it is kept, so on a busy node this takes most of the writes off the OSDs: on the reference node, about 15 TB a day.

## Choosing the drive

The drive is a consumable: it takes every job's writes, and it is replaced when it wears out.

- **A whole drive, given to the pool alone.** Never the drives the host boots from, whose mirror would wear out with the operating system on it, and never an OSD. The node proves at every start, and `billet check` proves on demand, that the pool's devices are one drive holding nothing else.
- **Consumer TLC NVMe is enough**, bought for its endurance per dollar (its TBW rating), not its speed. At 15 TB a day, a 4 TB drive rated for about 2,400 TBW lasts about five months. Avoid QLC drives. Two drives striped together cost the same per TBW, cannot be proved a drive of their own, and lose every guest if either fails.
- **Check for a free slot first**: an on-board M.2 slot, or a PCIe adapter.

## Making the pool

`billet node thin-pool init --disk PATH --erase NAME` takes a whole, blank drive (it refuses one holding any filesystem, RAID, LVM or BlueStore signature), erases it and makes the pool on it, writing the partition labels `billet-thin-metadata` and `billet-thin-data` ([the CLI reference](../reference/cli.md)). Then name the partitions in `node.firecracker.root_pool`:

```yaml
node:
  firecracker:
    root_pool:
      metadata: /dev/disk/by-partlabel/billet-thin-metadata
      data: /dev/disk/by-partlabel/billet-thin-data
      fill_limit_percent: 85
```

A node's start activates the pool and never makes one. A node with a root pool does not yet serve workspaces, goldens or their views: those disks must stay in Ceph, and the routing that keeps them there is still to be built ([ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)'s amendment of 2026-12-04). Until it is, give a pool only to a node that runs jobs alone.

## Reading its wear

The host role installs smartmontools and leaves smartd off. The role's hourly health alert reads every NVMe drive on the host, whether or not Ceph answers, and mails once for each drive past `billet_ceph_wear_alert_percent` (80 by default) or reporting a critical warning. The node reports the same drives as `billet_node_drive_wear_ratio{drive}`, `billet_node_drive_written_bytes{drive}` and `billet_node_drive_critical_warning{drive}` ([metrics](metrics.md)). `billet check` prints one line per drive, marks the pool's own, and fails when the pool's drive is failing.

## When the pool cannot take a launch

A launch is made as an RBD clone in the cache pool instead, as on a node without a pool, whenever the pool cannot take it:

- the pool's data or metadata is past `fill_limit_percent`;
- the pool is out of space, read-only, asking for a check, or failed;
- the pool's fill cannot be read;
- the root disk is larger than the pool's free data;
- the pool could not be proved and activated at the node's start (the node tries both again at the first sweep at least five minutes after its last try, so within about ten minutes, and never makes a pool).

The node keeps its capacity, and that job's writes go to the OSDs. Before each such clone the node writes the cluster and pool it is made in into the launch's jail, so its teardown discards it there, and a node configured since with another cluster keeps the jail for a person rather than discard anything elsewhere. Each launch made there is counted in `<node.state_dir>/root-pool-fallback.json` once its clone is made, and a launch the node cannot count fails; the next launch on the pool clears the count. `billet check` warns on the record, and the node's metrics report it as `billet_node_root_disk_fallbacks{reason}` and `billet_node_root_disk_fallback_since_seconds`. Any other failure on the pool still fails the launch.

Guests already running on a pool that ran out of space or failed have lost writes. They are stopped and their jobs recorded as disrupted, as ADR-033 describes.

A discarded root disk is removed by the root disk's own purge, which the discard wakes, off the node's command path, and again by the purge after each sweep; the pool's volumes go before the store's trash, which deletes an image at a time. The purge discards the volume's blocks first, so the drive is told which blocks are free; a thin volume's delete does not tell it. It discards 4 GiB at a time, each only while nothing holds the volume open (waiting up to two seconds for udev's probe of the device to end) through a descriptor it opens and requires to be the device of that name, by number, and leaves the volumes' lock free between two chunks, so a launch waits for one chunk at most: up to about two seconds and the discard itself (179 ms for 4 GiB on the reference drive). Like the store's purge, it yields to the jobs on its host: while the host's IO pressure (`/proc/pressure/io`, `full avg10`) is past 10%, a chunk waits fifteen seconds at a time, at most two minutes, and a whole pass waits at most ten, then trims anyway. Right before each chunk, each removal and a launch's removal of its own earlier record, it reads the pool, and marks the guests on it first if the pool is out of space or failed, since a pool that gets blocks back goes back to writing and would no longer say so. A pool that runs out of space and gets room back between two of the node's readings, five seconds apart, is not seen; #707's follow-up watches the pool's own events for that. `billet check` says how many discarded volumes are waiting for the purge, which happens while the node runs without its pool.

Remove `node.firecracker.root_pool` from a node only once it is drained and `billet check` reports no root disks recorded on the pool at all: nothing else removes them, and each keeps its origin, and the generation it was cloned from, in the store. A volume discarded across a reboot has no device for the purge to trim, so its blocks go back to the pool without the drive being told. `billet check` warns while any wait on a pool the node no longer configures. A node rolled back to a release from before 2026-12-04's root pool fallback treats those volumes as in use and leaves them until it is rolled forward.

## Replacing the drive

A worn drive that still works holds the root disks of the jobs running on it, and a falling-back launch moves only new jobs. Replace it as you would any change that stops a node's jobs:

1. Drain with `billet drain --wait` on the control plane (a drain is deployment-wide; `billet resume` reopens it). It returns once the hosts it expects hold no compute. A host it reports excluded without proof, such as one forcibly decommissioned, is not covered, and may still run a guest whose root disk is on the pool or, after a fallback, in Ceph: do not stop it until no Firecracker VMM runs on it: in a root shell on the host, `pgrep -af '[f]irecracker[^ ]* --id '` prints nothing and exits 1. It matches a VMM's whole command line, its executable (every one the jailer runs is named for Firecracker) followed by its `--id`, so neither the command that runs it nor a process that merely names Firecracker, such as the node's own `--config`, matches; a process's own name is cut to 15 bytes (`firecracker-v1.`), so a match on that alone can miss one. Measured on 2026-12-04: it listed exactly the reference host's 13 running VMMs, and exited 1 on a host with none. It matches each process's whole command line, which names the VMM's executable, and the jailer runs none whose name lacks `firecracker`; a process's own name is cut to 15 bytes (`firecracker-v1.` on the reference host), so a match on that alone can miss one. Then run `billet check` on the node: it must say every root disk recorded on the pool is discarded (`N root disk(s) recorded on the pool, N of them discarded`). A root disk recorded and not discarded is a guest's disk still in use; do not go on. A node stopped with `node.stop: handoff` leaves its guests running, so stopping its service alone is no proof.
2. Stop the node and the host, replace the drive, and boot. The old pool's device-mapper devices are gone after the reboot; without one, remove them (`dmsetup remove`) before the next step, since a start finds a pool of its name still loaded and proves it again rather than the new one.
3. Run `billet node thin-pool init` on the new drive. It writes the same partition labels, so the configuration does not change.
4. Start the node and resume it. It proves and activates the new pool.

A drive that has already died has taken its guests' disks with it. Where the node read the pool failed or out of space, or had marked its guests before, they are stopped and their jobs recorded as disrupted; where it could not read the pool at all and had marked nothing, it says it cannot tell, and their outcome is unknown until a person looks. New launches go to Ceph. A node that was started without its pool asks for it again at the first sweep at least five minutes after its last try, so it takes the new drive within about ten minutes of `thin-pool init`; a node whose pool failed after it started keeps the failed pool until it is restarted.

Volumes the registry recorded on the old pool are removed from the new one as done, since the registry never reuses a thin id. A replacement drive must be blank, and `thin-pool init` refuses one that is not; never move a drive with a pool on it from another node, whose thin ids this node's registry did not give.
