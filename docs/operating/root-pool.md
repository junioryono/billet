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

The node keeps its capacity, and that job's writes go to the OSDs. Each such launch is recorded in `<node.state_dir>/root-pool-fallback.json`, which the next launch on the pool clears. `billet check` warns on the record, and the node's metrics report it as `billet_node_root_disk_fallbacks{reason}` and `billet_node_root_disk_fallback_since_seconds`. Any other failure on the pool still fails the launch.

Guests already running on a pool that ran out of space or failed have lost writes. They are stopped and their jobs recorded as disrupted, as ADR-033 describes.

A discarded root disk is removed by the node's purge after its sweep. The purge discards the volume's blocks first, so the drive is told which blocks are free; a thin volume's delete does not tell it.

## Replacing the drive

A worn or dead drive needs no drain. While its pool cannot be proved, the node runs on Ceph:

1. Replace the drive, stopping the host if its slot needs it, and run `billet node thin-pool init` on the new one. It writes the same partition labels, so the configuration does not change.
2. The node proves and activates the new pool at its next start, or, if it is running without a pool, within about ten minutes.

Volumes recorded on the old pool are removed from the new one as done, since the registry never reuses a thin id.
