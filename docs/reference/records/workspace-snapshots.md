# Workspace snapshots

What Firecracker actually did when one warm guest was snapshotted and restored many times, measured on 2026-10-16 on the reference deployment's Firecracker node (`linux-01`: 128 hardware threads, 499 GiB, host kernel 7.0.0-38-generic, Firecracker v1.16.1), for the facts [ADR-017](../decisions/adr-017-workspaces.md) relies on. The guest was a production golden generation of the `ubuntu-2404-x64` runner image with its paired guest kernel (6.1.155), given a probe agent that answers over vsock and a fixed address on `eth0`. Nothing on the node's own bridges, chroot base or uid range was used.

## Method

A probe template was cloned from the golden into the cache pool under a name billet never gives, so the orphan sweep leaves it alone, and the agent was written into it. A base VM (2 vCPUs, 2 GiB) booted from a clone of that template, with logging, the root drive, `eth0` on a tap in a network namespace of its own, MMDS V2 and vsock configured through the API before `InstanceStart`. Once its agent answered and it had idled for a while, it was paused and given a Full snapshot, its disk was snapshotted in Ceph, and it was killed without being resumed. Forks were each a new Firecracker process in a new namespace with the same tap name and the same guest address, on an RBD clone of the captured disk. Each was:
1. given logging before load;
2. loaded paused from the one snapshot (File memory backend);
3. given a fresh MMDS document;
4. resumed.

Batches of 1, 5 and 10 forks ran concurrently, after the snapshot had aged about a minute. The raw VMM ran outside the jailer for these; the memory-file and pinning checks then ran under the real jailer with an unprivileged uid.

## What was measured

| Question | Measured |
|---|---|
| Cold boot of the golden to its agent answering | 3.1 s (the runner image under systemd, with no application stack) |
| Full snapshot of a running 2 GiB guest | 4.0 s; a 2 GiB memory file and a 26 KB state file |
| `/snapshot/load`, paused | 4 to 5 ms |
| Process start to the fork's agent answering | 31 to 38 ms per fork |
| Wall time for a batch, including the RBD clone and map and the namespace | 1 fork 0.29 s, 5 forks 0.34 s, 10 forks 0.52 s |
| Memory per fork, a few seconds after resume | 11.4 to 11.6 MiB private dirty each; 10 forks were 1,210 MiB RSS but 227 MiB PSS together, against 504 MiB for the running base |
| A VMGenID device in the guest | yes: ACPI `VMGENCTR:00`, bound to the guest kernel's built-in `vmgenid` driver, in the base and in every fork |
| The guest kernel's random output across forks | different in 10 of 10 forks |
| A userspace RNG seeded before the snapshot | **the same value in every fork** (Python's `random`, seeded at agent start: one distinct value across 5 forks and across 10) |
| `/proc/sys/kernel/random/boot_id` across forks | **identical** in every fork, and equal to the base's |
| MMDS after a paused load | `GET /mmds` answered `200 {}`; a `PUT` before resume was what the guest then read |
| Logging and metrics configuration | before load `204`; after load `400` with "The requested operation is not supported after starting the microVM." for both `/logger` and `/metrics` |
| The same tap name and guest address in every fork | every fork answered HTTP 200 from inside its own namespace |
| An established vsock connection across a snapshot of a running VM | the next read returned end of file; a new connection after resume was answered, so the listener survived |
| The guest's wall clock after a restore | 64 to 75 s behind the host, for forks restored 60 to 70 s after the snapshot; consistent with a clock resuming near capture time, though its exact progression was not established |
| The memory file under the jailer | a hard link into the chroot, root-owned and mode 0444, restored and ran; the jailed uid could read it and could not open it for writing |
| Replacing the memory file by rename while a fork runs from it | the fork kept running and answered requests that touched its memory |
| Truncating the memory file in place while a fork runs from it | the VMM was gone within a second |
| `network_overrides` on load, pointing `eth0` at a tap with a different name | the fork answered HTTP 200 through the renamed tap |
| `vsock_override` on load | the agent answered on the overridden socket path |
| `clock_realtime: true` on load, guest on its default clock source | accepted (`204`), but the guest was still 68 to 150 s behind for snapshots aged that long; the guest's clock source was `tsc` (`kvm-clock` available, unused) |
| `clock_realtime: true` on load, golden booted with `clocksource=kvm-clock` (host on `tsc`, Linux 7.0) | the fork was 0.02 s from the host after more than a minute; cold boot to the agent was 3.9 s, and the fork's agent answered 118 ms after its process started |

## What it means for ADR-017

- **Speed and memory.**
  - A paused load took 4 to 5 ms, and a fork's agent answered 31 to 38 ms after its process started.
  - A few seconds after resume, each fork had 11.4 to 11.6 MiB of private dirty memory, and the ten forks together had 227 MiB PSS (the running base had 504 MiB RSS).
  - These cover the probe guest with no application stack. They do not establish the total host memory cost, or memory and readiness under an application's load, which are still to be measured.
- **Reseeding.**
  - The VMGenID driver was bound, and kernel random samples taken a few seconds after resume differed across ten forks. This probe did not establish that VMGenID caused a reseed, or when one happened, because other entropy sources were not controlled.
  - The Python RNG seeded before capture returned the same value in every sampled fork, which shows duplicated userspace state: the case the restore barrier exists for.
  - `boot_id` was identical in the base and in every sampled fork, so it cannot tell these forks apart. Whether userspace can change it was not tested.
- **Ordering.** MMDS and logging behave as the record states: logging before load, MMDS after load and before resume.
- **Network and vsock.**
  - In the baseline batches, every fork answered HTTP from inside its own namespace, with the same tap name and guest address.
  - In the snapshot-and-resume check, an established vsock connection returned end of file, and a new connection after resume was answered.
  - Restoring with a changed guest CID was not tested. A different socket path through `vsock_override` was, and a different tap name through `network_overrides` was, and both worked.
- **Clock.** Without help, forks restored about a minute after capture were 64 to 75 s behind the host. That is consistent with a clock resuming near capture time, though its exact progression was not established. Firecracker's `clock_realtime` fixed it only when the guest kept time on `kvm-clock`: booting the golden with `clocksource=kvm-clock` brought a fork within 0.02 s. With the guest's default `tsc` it did nothing, which is the case its documentation describes. Only snapshots aged a minute or two were tried.
- **The memory file.** A golden's memory file can reach a jail exactly as the kernel does, by a root-owned, read-only hard link, with no bind mount. Rebuilds must write new files and rename, never rewrite one in place, because a running fork depends on the inode.

Not measured here: an application stack's readiness after restore, the restore barrier itself, a suspension's crash matrix, home isolation, fork copying, the compatibility refusal and admission. Those need the implementation.

## Through billet's provider, 2026-10-22

The 2026-10-16 measurements above drove Firecracker by hand. This is the same primitive through billet's provider on the reference deployment's Firecracker node (`ubuntu-01`: 128 hardware threads, 499 GiB, EPYC 7763, the specification the section above gives `linux-01`; Ceph 20.2.3, Firecracker v1.16.1, guest kernel 6.1.155), with production jobs running beside it (load average 37 to 58): `TestRealFirecrackerRestoresAGoldenAsManyForks` (#508, item 4) captures a 2 vCPU, 1 GiB guest of the `ubuntu-2404-x64` runner image once and restores it in concurrent batches, each fork through `Restore` with the evidence the capture answered, in its own jail with its own uid and tap, from the one published memory file, on its own clone of the golden's system disk. Times are from `Restore` being called to the VMM running, and include claiming the jail, the RBD clone and map, linking the snapshot and the load.

| Batch | Run 1: batch, median fork | Run 2: batch, median fork |
|---|---|---|
| 1 fork | 0.88 s | 1.05 s |
| 5 forks | 0.54 s, 0.51 s | 3.03 s, 1.90 s |
| 10 forks | 1.31 s, 1.09 s | 1.95 s, 1.76 s |

The spread between runs follows the node's production load and the cluster's, not the batch size: a single capture-and-restore run within the same hour took 4.3 s to capture and 0.44 s to restore, and another 9.2 s and 1.79 s while a clone took 5.2 s against 0.4 s. The first run of this test also found a defect, since fixed: every launch hard-links the guest kernel into its jail, which moves the kernel's change time, and the digest of the kernel a restore checks was refused as changed while it was read, so 8 of 10 concurrent restores failed. Go's SHA-256 ran at 1.4 to 1.5 GB/s on this node's EPYC 7763 from memory, which is why a restore checks the published record against its evidence rather than digesting the memory again.

## A namespace per fork, 2026-11-30

[ADR-017](../decisions/adr-017-workspaces.md) runs each workspace in a network namespace of its own (#510). This is that network made by billet's provider and tested two ways.

**With real forks, on the reference deployment's Firecracker node** (`ubuntu-01`, host kernel 7.0.0-38-generic, iproute2 6.19.0, Firecracker v1.16.1, guest kernel 6.1.155, the `ubuntu-2404-x64` generation `g20261117014811`, production jobs beside it at a load average of 21 to 23): `TestRealFirecrackerRestoresForksIntoNamespacesOfTheirOwn`.
1. A 2 vCPU, 1 GiB golden serving HTTP on port 8080 was captured. Its record named the network its bridge's DHCP had leased it: `172.31.0.238`, `02:00:00:00:00:02`, behind `172.31.0.1/24`.
2. Two forks were restored from it at once as workspaces, both holding that address, each in its own namespace behind a veth from `10.231.0.0/18`.

| Question | Measured |
|---|---|
| Two forks restored into namespaces of their own concurrently, request to running | 773 ms and 762 ms (the clone 256 to 275 ms of it) |
| The relay's first `GET /` to each fork's preview port | answered 200 in 18 ms, each through its own namespace |
| The relay to port 22 | refused by `DialWorkspace` before any socket; a socket opened in the namespace to the guest's port 22 failed, refused by the namespace's own rule |
| The other fork's namespace to the first fork's veth address, port 8080 | failed |
| A peer namespace routed to the workspace range through the host, to the same address | failed, and the host's forward rule counted it |
| The host's own process to the same address | failed, and the host's output rule counted it |
| The fork's DHCP renewal (`networkctl renew`, every few seconds) | answered by the namespace: 25 s after restore its address, the golden's, had 3599 s left and the namespace's reply rule had counted; with the responder disabled it had 3574 s left and nothing was counted |
| The fork's egress, its list `example.com` | `https://example.com/` answered 200 through the workspace's resolver and the bridge's dnsmasq; `https://1.1.1.1/` was refused (`000`), where the golden on the bridge had reached it (301) |
| Restore to running across runs | 0.76 to 2.24 s per fork, with the node's load and the cluster's; the relay's first answer 14 to 18 ms |
| After both were destroyed | no workspace veth, no namespace, no workspace table, no clone, snapshot or egress element left on the node |

**On a real kernel, with the guest a stand-in** (the shared test host: Ubuntu 24.04, kernel 7.0.0-1014-aws, iproute2 6.1.0, in a network namespace thrown away for it): `TestRealWorkspaceNetworks`. The provider's own path made two workspaces' networks:
- the namespace and its veth, with the host's end sent to the host's namespace by a handle;
- the guest's list through the egress package;
- the namespace's and the host's rules, each proved from nft's listing;
- the guest's DHCP.

A tap carries frames only for a process holding it, and no VMM ran here, so each guest was a namespace on a veth named as its tap. Each guest held the golden's address and hardware address, as a fork resumes holding them. Measured:
- the relay reached each guest's preview port and no other;
- another workspace's guest, a peer and the host's own process were refused, the latter two counted by the host's rules;
- the guest resolved a listed name through its own resolver and reached the address it answered;
- an address nothing answered was refused, and so was the host itself;
- a DHCP renewal, unicast and as a broadcast rebinding, was granted the golden's address;
- after teardown the veth went, and the namespace went with it within moments of its last handle closing.

Breaking the host's forward refusal once (a rule that matches nothing) failed the test on its counter, while the peer was still refused by the namespace behind it: the two layers are independent.

**Found on the way, and kept as rules:**
- **A namespace named by a pid is that pid's main thread's.** A device sent to `netns <pid>` landed in a namespace a test helper had left the process's main thread in: a goroutine locked into another namespace and ended stays there if it is on the main thread, because the runtime never ends that thread. So the host's end of a veth is sent to the node's own namespace by a handle the node holds, never by its pid, which `ip` accepts as a path (iproute2 6.1.0 and 6.19.0).
- **`net.Resolver` dials from goroutines of its own.** On threads in whatever namespace they are in, it reached the test's upstream from the host directly and admitted nothing. Anything that must run in a namespace makes its socket on the thread that entered it; `workspacenet`'s dial and DHCP socket do.
- **sysfs shows the devices of the namespace that mounted it.** A test under `unshare -n` alone reads the outer host's `/sys/class/net`, so it remounts sysfs (`unshare -nm`).

- **A fork's resolver cache is its golden's.** The guest's `systemd-resolved` resumes with what the golden looked up, and an address answered from that cache never passes the workspace's resolver, so the list never admits it and a connection to a listed name is refused until the cache entry expires (dnsmasq caps answers at 300 s). The real-fork test flushes the cache before each lookup. A golden for workspaces is to flush it at its restore barrier; that belongs to the golden build (#518).
- **A renewal's reply is an established connection's.** The namespace's counted DHCP rule saw nothing until it came before the rule accepting established traffic.
- **A fork of a golden held early in its boot resolves nothing at first.** With #508's golden build, captured at its hold with no command, a fork's command starts at its release while its resolver is still coming up. Across three runs on the reference node (2026-11-30, a session generation of `ubuntu-2404-x64@g20261117014811` carrying this branch's agent), its first round resolved no name, and by its fourth to eighth it resolved `example.com` and reached it. The real-fork test waits for that, within 90 s, rather than reading once.
- **A workspace's list judges its replies too.** The egress table's Routed chain sees every packet the veth brings the host, a listener's SYN-ACK included, and refuses one to an address the list does not admit. A test that proves one layer refuses alone takes the list off the veth first, and proves with neither layer and no list that the peer and the host connect; otherwise the list's refusal of the reply passes for the layer's. The stand-in test does, at the namespace's end of the veth (its input chain) and at the guest by a route the test adds (its forward chain), and each of the namespace's two policies and the host's forward refusal turned into an accept fails it.

**Not measured here:**
- a lease left to run out entirely (an hour) without the responder;
- the guard's caps on what guests send off the host, which do not yet cover a workspace's veth.

**Under the node unit's sandbox:** the stand-in test ran inside a transient unit with the node unit's hardening (`ProtectSystem=strict`, `PrivateTmp`, `ProtectHome`, `ProtectKernelModules`, `RestrictSUIDSGID`, `LockPersonality`, `SystemCallArchitectures=native`), with `/run/netns` writable only for its own stand-in namespaces, which billet's path never names.

## Holding, sharing and removing a golden, 2026-11-30

The rest of #508 measured on the same node (`ubuntu-01`, Ceph 20.2.0 client, Firecracker v1.16.1), beside its production guests. The golden generation was a session clone of `ubuntu-2404-x64@g20261117014811` carrying this change's agent and guest billet, labelled with the production generation's kernel, architecture and contract, and every image, snapshot and jail was named for the session and removed afterwards.

**What rbd does, probed first with throwaway images:**
- `rbd import` keeps a file's exact size (70,001 bytes, not a multiple of 512, came back 70,001), `rbd export` writes exactly that length, and both refuse a destination that exists (exit 17). 64 MiB imported in 0.52 s and exported in 0.14 s.
- `image-meta set` on a golden that is mapped, held open and written by the kernel client holding its exclusive lock answered in 80 ms; the device stayed writable and no client was blocklisted.
- `rbd children` of an image lists a clone of a generation already removed to the snapshot trash.
- With a fork alive: `snap rm` of its generation succeeds, `rbd rm` of the golden is refused (exit 39), `trash mv` succeeds, and `trash rm` is refused (exit 39). Once the fork is gone, the trashed snapshot leaves by itself and `trash rm` succeeds. The fork stayed readable throughout.
- `ceph fsid` answers as the node's cephx user.
- A clone mapped by the kernel client puts no watcher on its parent: `rbd status` of the parent named none while the mapped clone named one. So a reclaim can refuse a golden its builder still maps without being refused for its forks.

**Through billet's provider** (`TestRealGoldenIsHeldSharedFetchedRestoredAndReclaimed`; runs 1 and 2 on the first version, run 3 on the last, with the release answered by the hand-off, every share and reclaim under the share lock, and a reclaim refused while the builder still ran):

| Step | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| Launch a 1 GiB golden build, wait for its hold, capture and publish | 11.1 s | 17.0 s | 11.4 s |
| Share its files into the cache pool | 1.3 s | 2.4 s | 3.8 s |
| Fetch them back under another name and digest them on arrival | 1.7 s | 1.7 s | 2.2 s |
| Restore a fork and release it from the hold, each of three | 0.53 to 0.55 s | 0.54 to 0.64 s | 0.58 to 0.59 s |
| Purge pass that deleted the reclaimed golden, over the whole pool's trash | | 3 min 54 s | 3 min 45 s |

One run between them failed its cleanup: the forks' root disks and the reclaimed golden went in one purge pass, the golden's `trash rm` answered exit 39 while a fork's disk was still being deleted, and the golden was held until the hourly recheck. A purged root disk now makes a held golden due again, at most once a minute.

All three runs removed the local copy and reclaimed the golden from the cluster while the three forks ran, and the forks went on running. `GoldenHolds` reported each fork and its clone. `TestRealFirecrackerRestoresAGoldenAsManyForks`, now restoring from a golden build at its hold, restored and released 1, 5 and 10 forks in 0.42, 0.56 and 0.80 s as batches (medians 0.42, 0.56 and 0.70 s). `TestRealFirecrackerRestoresACapturedMicroVM` captured a 1 GiB golden build in 8.1 s.

**What this does not establish.** The share and the fetch ran on one node, which is the path a second node of the cluster takes but not a second node. The guests ran no job after their release, so the time a fork now spends on the agent's per-lease setup, which a golden captured at its hold no longer has done, is unmeasured (#939). Making a fork unique before it runs is #938's, measured below.

## A terminal across a restore and a snapshot, 2026-11-30

`TestRealFirecrackerTerminalAcrossARestoreAndASnapshot` (#511), on the reference deployment's Firecracker node (`ubuntu-01`, Firecracker v1.16.1, guest kernel 6.1.155), on a session clone of `ubuntu-2404-x64@g20261117014811` carrying this branch's agent and guest billet. Production jobs ran beside it, and the generation was removed afterwards.

The test captures a golden build at its hold, then restores a fork of it with a terminal asked for. It reaches the fork's terminal as the plane does: on a relay stream (`internal/relay/mux`) that the node's side answers with `DialGuest`. Then, with a session open, it pauses the fork, writes a Full snapshot through its own VMM (test-only, never billet's `Capture`) and resumes it. That is what a suspension's capture does to a running workspace whose suspend is aborted. Two runs gave the same answers, and a third on 2026-12-01, after the relay's final review rounds, agreed apart from what the idle session read:

| Question | Answer |
|---|---|
| The guest CID after a restore | 3, the same as the golden's. billet gives every guest CID 3, private to its VMM, and a restore's `vsock_override` replaces only the socket's path, so "a restore with an updated guest CID" does not arise. |
| A vsock listener open at the capture, after the restore | It answered: the restore's release of the hold goes over the listener the golden's guest held at capture, through the overridden socket. |
| The fork's own terminal | It answered 2.5 s after the restore was asked, started by the agent after its release from the fork's own metadata, through a relay stream. |
| An established session across a snapshot and resume of the running guest (2.1 to 2.4 s) | Idle, it did not end (10 s, and 30 s in the first run). In the first two runs it said nothing; in the third it carried 3 frames (77 bytes), what the shell had written before the snapshot reached the host, and no end. The first write after the resume then ended it: the host side read the end of the stream with no answer. |
| A new session after that | It was answered and ran a command. |

**What it means for the relay.** A snapshot resets an established vsock connection, as the 2026-10-16 sample found. But the host's side learns of it only when it next writes, not by reading. A terminal a person types into therefore ends on the next keystroke, and the client reconnects (attach's close code 4502). A session nobody types into stays open on the host until its stream is closed some other way: its grant ending, the workspace moving to another compute, or the person leaving. A suspension that runs (#514) destroys the VMM, which closes the host's side outright.

**What this does not establish.** The snapshot was taken of a fork running a job's agent, not of a workspace behind #514's suspension barrier. A preview's TCP connection through the workspace's namespace was not snapshotted.

## A workspace's checkout swapped into a restored fork, 2026-11-30

ADR-017 made the guest mounting a workspace's checkout after a restore conditional on a dated probe of the drive swap. Measured for #976 on the same node (`ubuntu-01`, Firecracker v1.16.1, host kernel 7.0.0-38, guest kernel 6.1.155, Ceph 20.2.0), with a session clone of `ubuntu-2404-x64@g20261117014811` carrying #976's guest billet and an agent that took its workspace branch for every guest, so a job's fork exercised it. Every image, volume, snapshot and jail was named for the session and removed afterwards.

**The swap:**
- A golden build, its every cache slot a zero-length placeholder, held and was captured; a fork restored from it was released in 424 to 486 ms.
- Cache slot 0 of the fork was replaced with a freshly created 1 GiB RBD image mapped on the host (`AttachVolume`, 1 ms), and about 2 s after the restore the volume's size was merged into the fork's metadata.
- The guest kernel announced the new capacity with no rescan: `virtio_blk virtio1: [vdb] new size: 2097152 512-byte logical blocks (1.07 GB/1.00 GiB)` and `vdb: detected capacity change from 0 to 2097152`. The other slots stayed at 0.
- The agent formatted it and mounted it at `/workspace`; the guest's kernel logged the mount about 1.2 s after the capacity change.
- The detach took 91 to 109 ms. On the host, `blkid -p` then read the agent's filesystem (`LABEL="billet-checkout"`, ext4, 262,144 blocks of 4 KiB, mount count 1), and `rbd du` 72 MiB used of 1 GiB.

Three runs, the same each time.

**Two traps for whoever measures this next.** The VMM's writes sit in the host's page cache of the RBD device until the detach writes them back, so the volume read from the host before the detach shows nothing of the guest's. And krbd refused `dd iflag=direct bs=4096` on the device with EINVAL, so `blkid` after the detach is the read to trust.

**What this does not establish.** One restore of one fresh volume: a volume carried across a detach and attached to a second VMM, and cached reads and writes across that, are still to measure, with #514's suspend and resume, which are what move a checkout from one VMM to another.

## The restore barrier (#938), measured 2026-12-01

On the reference deployment's Firecracker node (`ubuntu-01`, Firecracker v1.16.1, guest kernel 6.1.155), with session generations of the production `ubuntu-2404-x64@g20261117014811` carrying this change's guest billet: main's agent for the tests, and a probe agent that reported each guest's state over vsock for the rest.

| Question | Measured |
|---|---|
| The kernel's log after a restore | `random: crng reseeded due to virtual machine fork` was the first record after the sequence number the hold kept, in every fork (sequence 374 after 373, and 377 after 376) |
| The fork's clock at its release, before the barrier | 34 s behind its node; the clock source was `tsc`, and NTP in the guest corrected it seconds later |
| The fork's clock at its release, with the barrier | within the moment of the node's time |
| What the image bakes that every guest shares | SSH host keys (ecdsa, ed25519, rsa) and Docker's `/var/lib/docker/engine-id`; `/etc/machine-id` is written at first boot, and `/var/lib/dbus/machine-id` links to it; the hostname is `billet-guest` in every guest |
| Running services at the hold, 4 s after boot | billet-agent, cron, dbus, haveged, podman, polkit, rsyslog, systemd-hostnamed, journald, logind, networkd, resolved, timesyncd, udevd, udisks2 |
| Units with a process in their cgroup once boot has finished (3.8 s, `degraded`, multipathd failed in the image itself) | `init.scope`, the above and containerd, ModemManager, php8.3-fpm and systemd-timedated; snapd at most holds; `dmesg.service` still copying the boot's kernel log at one golden's hold in 24, which until it was in the table made that golden `unfit` |
| snapd's device key in the image | none: `/var/lib/snapd/device` absent, the device not registered |
| `GetMachineId` at the golden's hold | logind and systemd answered the golden's machine id over `Peer.GetMachineId`; the bus daemon refuses its own (`Access denied`) |
| After the barrier, in each of three forks | a machine id, hostname (`billet-` and its first twelve digits), host keys (each a whole pair, commented with the fork's hostname) and Docker id of its own; logind, systemd and hostnamed each answering the fork's machine id over `Peer.GetMachineId`; the bus's id (`org.freedesktop.DBus.GetId`) differing from the golden's and from each other's; journald writing under the new machine id; the address and routes kept; the marker in `/run/billet/unique` |
| What the barrier cannot change | `boot_id`: the golden's in every fork |
| A restart of snapd, then a stop of it, with five and ten forks restored at once | each waited past the 30 s command bound in some forks, on what the golden had snapd doing, and those forks were refused; `systemctl kill` then refused the unit whose stop had begun (`Failed to send signal SIGKILL to auxiliary processes ... Invalid argument`, systemd 255); ending it by its cgroup's `cgroup.kill` after `stop --no-block` took under a second, and a cgroup removed between the open and the write answered `ENOENT` |
| Every service started again before the clock steps, with ten forks restored at once | `systemd-networkd-wait-online` was restarted by systemd with `systemd-networkd`, which it requires, in 2 of 10 forks, after the restart that asked for it had returned, and those forks were refused; ended whole once systemd's jobs had finished, 216 of 216 forks of a golden that also reports the guest's journal were released over fourteen runs, ten at once and in batches of 1, 5 and 10 |
| A timer's service started when systemd re-executes | The plain golden refused 2 of 144 forks over nine runs, `not-unique services`, with the reason unseen; a plain golden whose hold reported its own log only after a refusal found it in 1 of 48 forks: `podman-auto-update.service`, its timer's, came while the services started again, and was refused as a unit the barrier did not know. Ended like any service that came, 192 of 192 forks of that golden and 48 of 48 of the plain golden were released over seven runs |
| A fork from request to running | 1 fork 2.7 to 9.3 s; 5 forks 3.0 to 9.6 s; 10 forks 2.9 to 16.3 s (twenty-four runs; 16.3 s once, every other fork under 9.8 s), against 0.53 to 0.64 s before the barrier |
| `TestRealFirecrackerRestoresAGoldenAsManyForks` | 1, 5 and 10 forks of one golden, thirty runs (the last fifteen with the sweep of what the golden started; the last six with each unit killed whole before it starts again, systemd asked for its machine id, the proof's barrier revision, the bracketed clock and the hold answering only the host's CID; the last three with the bus and systemd before the clock, units judged by their cgroup's path against systemd's, the SSH server's and Docker engine's configuration judged, and the identity proved again last; the last three with no `clock_realtime` on load, units that came while the barrier ran dated by systemd, the SSH server's and Docker engine's units and options read as they read them, and an ended service's socket started again; the last three with the keys `sshd -T` says it would load, the units' programs and environment read, scopes that came refused, the on-demand sockets stopped before their services end, and the layouts proved again last; the last six with every service started again before the second mark and the clock, the on-demand sockets quieted in the golden, and the units' own files judged; the last six with what systemd started during the restarts ended once its jobs drained, and every fork recorded released, the last six also with every unit's own files read from a whole answer; two of those nine runs refused one fork each, for a timer's service the barrier did not know, and the last three ended it as it ends any service that came), every fork released proved unique and no machine id, host keys, hostname or Docker identity shared between any two forks of a golden |

**What this does not establish.** Only the reference runner image was classified, over 24 goldens and the forks above; another image's units are refused until they are, and a boot job this sample never caught at a hold makes a golden `unfit` until it is in the table. The barrier's refusals were proved on fakes, and on real guests only for a service it could not end in time and a unit it did not know: every other real fork passed. The sweep's kill of a process a restart left behind was proved on fakes only: no reference golden held one at its hold to be found. An aged golden (hours to days) was not tried, and nor was arm64: if its 6.1 guest kernel's VMGenID driver does not bind there (not measured), an arm64 fork never sees the reseed and stays held, which is the barrier refusing what it cannot prove.

## A warm application stack in a guest (#518), measured 2026-12-03

What a Docker Compose stack does inside a guest of the production image. It decides how the restore barrier treats a golden whose warm services run (ADR-017, "Only what does not depend on the checkout stays warm"). Measured on `ubuntu-01`, 06:13 to 06:45 UTC, with production jobs beside it at a load average of about 33. There were two runs, each one job guest of `ubuntu-2404-x64@g20261203023255` with its paired kernel `vmlinux-6.1.155-2e2ef2c06fbb`, 4 vCPU and 4 GiB, inside `internal/realsandbox`, driven through its terminal by a probe test that was not committed.

**The guest.** Docker 28.0.4 and containerd 2.4.2, on the systemd cgroup driver and cgroup v2, with systemd 255. `docker.service` and `containerd.service` both run with `KillMode=process`, and `live-restore` is off by default.

**The stack.** A compose project of `postgres:16-alpine` (a named volume, a healthcheck) and `valkey/valkey:8-alpine`, both `restart: unless-stopped`. It came up healthy in 18 s, its images pulled from Docker Hub.

| Question | Measured |
|---|---|
| Where a container runs | `system.slice/docker-<64 hex>.scope`, a systemd scope carrying its compose project and service as labels |
| Where its shim runs | `containerd.service`'s own cgroup, beside containerd |
| `systemctl restart docker.service`, live-restore off | every container restarted (new pids, brought back by its restart policy); warm state lost, disk data kept |
| `systemctl restart docker.service`, live-restore on | every container kept, same pids, Postgres's rows intact |
| The barrier's way on `docker.service` (stop, `cgroup.kill`, start), live-restore on | every container kept, same pids, rows intact |
| `systemctl restart containerd.service` | every container and shim kept |
| The barrier's way on `containerd.service` (stop, `cgroup.kill`, start) | every shim killed; the containers came back restarted with new pids; warm state lost, the named volume's rows kept |
| What a warm container carries into every fork | its hostname (the container id), its bridge addresses (172.18.0.0/16), Postgres's `system_identifier`, Valkey's `run_id`; the Alpine images have no `/etc/machine-id` |
| `resolvectl flush-caches` | the guest's resolver cache emptied (9 entries to 0) |

**What it means for the barrier.** A warm container is kept across a fork's barrier only under these conditions:
- `live-restore` is on, so dockerd can be started again on the fork's identity (a new engine id) the way the barrier starts every unit again;
- `containerd.service` is started again by its main process alone, never by killing its whole cgroup;
- a `docker-<id>.scope` is admitted for a container whose compose labels name the golden's declared project and one of its warm services, and is not swept.

What a warm container carries on its disk crosses no VM, since each fork is a VM of its own, so none of it refuses a fork. What its process carries in memory, its userspace random state and any secret it made, would be the same in every fork, so the process is started again at each fork's release (`docker restart`, which goes through dockerd and so keeps the containerd rule above) unless the declaration says `keep_process` for it (ADR-017, decided 2026-12-03). The resolver cache is flushed at the barrier, which settles the note under "A namespace per fork" that a workspace's golden is to flush it.

**What this does not establish.** A golden captured with its warm containers running, and a fork of it restored through the barrier, with the time from a workspace's request to a healthy stack. That is the run #518 is done when.

## An application's golden restored to a signed-in preview (#518), measured 2026-12-04

The run #518 is done when: an application's golden built from its repository's own declaration, its warm stack carried across each fork's barrier and its checkout services started in each workspace, the workspace's preview reached through the owner's edge session and the application's own fixture user signed in to it.

**Where.** `ubuntu-01`, in two runs, 23:02 to 23:05 and 23:09 to 23:12 UTC, with the fleet's queue at 6 or fewer jobs waiting. The test is `TestRealFirecrackerApplicationGoldenRestoresToASignedInPreview` (`internal/e2e`), run inside `internal/realsandbox` on the e2e stack over the wire: a real control plane, node and Firecracker provider, the edge serving in process, and GitHub's side a stand-in, the repository being public. The guest is a session image never published: `ubuntu-2404-x64@g20261203023255` with this branch's billet, agent and units laid over it, and its kernel `vmlinux-6.1.155-f2b72fbbea96`, 4 vCPU and 4 GiB for every VM.

**The application.** [`billet-testbed/ws-reference-app`](https://github.com/billet-testbed/ws-reference-app) at `0625cbe` (the first run) and `05e0c9d` (the second, which adds a read-only `/ids` page): a login-and-session demo whose warm services are PostgreSQL 16 (its process restarted at each fork), Valkey 8 (`keep_process: true`) and an S3 emulator, and whose checkout services are a migration that seeds a fixture user (a one-shot), a Python api with a sign-in form on port 3000, and a worker. Every warm healthcheck runs every 2 s.

| Step | First run | Second run |
|---|---|---|
| The golden built and published, from the build's request | 1 min 54 s | 1 min 41 s |
| The first workspace running, from its create | 13 s (its launch 11.3 s, of which 9.3 s the restore and the barrier) | 11 s (9.2 s, of which 8.5 s) |
| Its stack healthy through its preview, from its create | 16 s | 13 s |
| The second workspace running, from its create | 10 s (8.8 s, of which 8.0 s) | 10 s (8.6 s, of which 7.9 s) |
| Its stack healthy through its preview, from its create | 13 s | 12 s |
| The fixture user signed in through each preview | yes, in both | yes, in both |

The build's time includes its images pulled cold from Docker Hub on a link shared with the fleet's own jobs, which read about 1.5 MB/s from Docker Hub that evening; a build on a link of its own, or with a registry mirror holding the images, would take less. The sign-in is the application's own: its session cookie, set through the preview and read back on its home page.

**What the two forks share.** Read from each workspace's `/ids` page through its preview, in the second run:

| What | Across the two forks | Why |
|---|---|---|
| Postgres's `system_identifier` | the same (`7715590104995688482`) | it is written once, in the data directory's `pg_control`, which every fork restores from the golden's disk; restarting Postgres's process at the fork does not change it |
| Postgres's and Valkey's addresses on the stack's bridge | the same (`172.18.0.2`, `172.18.0.4`) | the bridge and its leases are the golden's; each fork is a VM of its own, so nothing collides |
| Valkey's `run_id` | the same | Valkey is `keep_process: true`, so every fork runs the golden's very process, which is what `keep_process` says |
| The api's hostname | different | a checkout service is created in each workspace, not carried from the golden |

**Whether forks are independent.** Yes, as running systems: each fork is its own VM with its own copy-on-write disk, so a row written in one is never seen in another, and no address, port or process is shared between them. What they share are the golden's identities. Two forks' databases report the same Postgres `system_identifier`, so tooling that tells clusters apart by it takes them for one cluster: two forks should not stream WAL to, or back up into, the same repository or stanza, and a standby of one cannot be told from a standby of the other by that identifier. A process kept across forks (`keep_process: true`) carries everything it held in memory into every fork, its random state and any secret it made among it; the processes billet restarts at a fork (Postgres's here) carry none.

**What it means.** A fork's restore and barrier, its warm stack restarted and waited for, took 8 to 10 s against the barrier's 90 s bound, so the bound stays (ADR-017). A warm service whose healthcheck runs at Docker's default 30 s interval reads healthy about 30 s after its restart (measured on the shared host's docker 29.9, 2026-12-04), which would still leave about 50 s. Every build token the build minted was revoked before its capture.

**Found on the way.** Docker Hub sent the build's blob downloads to `production.cloudfront.docker.com`, which the reference app's first declaration did not list (only `production.cloudflare.docker.com`), so its pulls were refused at the build's resolver and the build recorded `failed: build`. A user should not find CDN hosts by failing: named registry presets are [#1513](https://github.com/billet-dev/billet/issues/1513).

**What this does not establish.** A cold build's cost on a link that is not shared, and a stack with Docker's default healthcheck interval.
