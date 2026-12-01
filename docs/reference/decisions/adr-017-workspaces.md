# ADR-017: Workspaces, long-lived environments forked from a warm snapshot

Proposed, 2026-10-16. Being implemented in stages. The snapshot primitive (#508) captures a running microVM into a published snapshot and restores one through the launch path, and every restore refuses a snapshot taken where it cannot run (#521, which carried #551). Each fork can run in a network namespace of its own, its ingress denied by the host but for the relay's connections to a preview port (#510). The workspace resource (#509, 2026-11-29) is a ledger record with a compute lease kind of its own, charged through the same placement as a tier and released only on proof; golden builds whose evidence the ledger accepts only from the build's own node process and carries back on every restore; launch, suspend, resume, fork and destroy over the node wire (protocol 52), carried out only on explicit requests by the control plane's workspace controller; the reclaim sweep of golden families no golden names; and `billet workspaces` for an operator. Firecracker implements none of the workspace capability yet (restoring into a workspace with its own volume, suspend, resume, the fork copy): that is #976 (decided 2026-11-29), which builds on this and on #508's golden lifecycle, after the network namespace (#510) and the restore barrier (#938, built 2026-12-01: a restored fork is proved unique before it is released). Until a backend runs workspaces the configuration refuses `server.workspaces`, so nothing a user can reach turns them on, and the lifecycle is proved end to end only on billet's simulated backend. The credential home's mechanism exists (#513): a node provisions an owner's CephFS home and proves its key confined before handing it out, a guest given one reaches only the storage network by a mark the host role's guard admits, the guest mounts it and prints a model credential, and the control plane mints a Bedrock credential, measured in the [credential homes record](../records/credential-homes.md). #509's workspace spec does not mount a home yet, and no edge or owner's command exists. Repository access exists (#512): each target may declare a workspaces App, created by `billet github-app create --workspaces` and verified in both directions by `billet check`; the workspace controller creates or forks a workspace only after GitHub, asked through that App by the owner's numeric ids (recorded on the workspace, migration 88), says the owner may write; a token is minted for that one repository by id and refused and revoked when GitHub's answer reaches more; and a running guest's token is replaced through MMDS and handed to git by `billet guest repository-token`, measured in the [workspaces App record](../records/workspaces-app.md). The launch that gives a guest its first token, and the renewal loop, are #976's. The Firecracker facts it rests on were first a reading of the documentation; those the [workspace snapshots record](../records/workspace-snapshots.md) has since measured (2026-10-16, v1.16.1) are marked so under Measure before accepting, and the rest are still to be measured before this is accepted. Relates to issue #28: accepting this record revises the exposure rule #28 states for HTTP views (see The edge), and its attach transport is meant to serve #28's SSH item too.

## Context

A coding agent now opens many changes in parallel, and each one is only verifiable with the whole application running: its services, its database with data in it, and the URLs a browser or a phone reaches it on. On one developer's machine that is a fixed number of local stacks, each minutes to boot and gigabytes of memory, and the machine runs out before the agent does. billet already runs compute behind a real boundary on its own hardware: jailed Firecracker microVMs, Ceph copy-on-write root disks, an outbound-only node wire, and secrets delivered through MMDS rather than argv. What it runs is one shape, a GitHub job: a lease bought when a runner starts, a VM that cold-boots, and compute released on proof it is gone. A workspace is a second shape on the same machinery, and most of this record is where the two differ.

## Decision

### What a workspace is

**A workspace is a VM for one task.** It holds an ordinary git checkout of one repository on a fresh branch, the application's whole stack running, and the agent process started with the task. It is reached by a person (attach, previews, an editor) and by the agent's own tools. It pushes a branch and opens a pull request through GitHub like any other client. billet adds no version-control system.

**A workspace is a resource of its own, not a lease with a longer TTL.** It is owned by one user in one organisation, it lives until it is removed, and it is never charged to a tier's escrow or advertised to GitHub. It is still bought before compute exists and released only on proof the compute is gone, through the same placement, capacity vector and custody rules a lease follows. A workspace's compute is a set of new command kinds on the node wire (launch from a golden, fork, suspend, resume, destroy), so a node that does not speak them is never sent one.

**Storage is admitted separately from compute.** A suspension releases compute and keeps its snapshot and disks, so compute capacity alone bounds nothing on storage. Persistent storage is therefore admitted under deployment and owner limits:
- create, fork and suspend each reserve the storage they need, temporary capture space included, before writing;
- a reservation covers the maximum growth its writable disks and the owner's home are allowed, copy-on-write growth while older generations are retained included, and the storage enforces that limit against the guest's own writes, so growing it is itself an admitted operation;
- a suspension keeps its storage charge after its compute is released;
- golden builds reserve compute and their maximum temporary and persistent storage under deployment admission before they start. A builder's compute stays charged until it is proved gone. Every artifact a build writes stays charged, failed and unpublished output included, until its removal is proved, and an unknown cleanup keeps the charge. Publication transfers the charge with no gap, and a published golden's storage stays charged while it is retained, including while any workspace pins it. A rebuild needs a reservation of its own and never overwrites a retained generation;
- insufficient or unknown headroom refuses the operation and never deletes existing work.

**Only explicit requests stop or delete a workspace.** Idle time produces a warning to the owner and a suspension recommendation; it never stops the VM, because a timer never authorises a teardown and an idle observation does not prove that a background agent or an outside operation has finished. Suspending and deleting are requests that name the workspace, made by its owner or an operator. Any automatic policy would be a change to that invariant, made in a record of its own.

### Goldens, and making a fork unique

**A workspace starts from a warm golden snapshot.** A golden is built by booting the application's image, bringing its stack to a healthy state, quiescing it (below), and snapshotting it. The VM that produced the golden is terminated and never resumed. Each workspace is a restore of that snapshot into its own jail with its own Ceph clone of the golden's system disk, so it pays for the pages it touches rather than for a boot.

**A golden restores only with its own system disk; a workspace's checkout is on a volume the golden never saw.** A restore brings back the guest kernel's view of every mounted filesystem, so putting a different disk under a restored mount risks corrupting it. So a workspace has two disks:
- **The system disk:** a clone of the golden's, holding the OS, the dependencies and the warmed services with their seeded data.
- **The workspace volume:** created for that workspace and never present in any golden, holding the git checkout.

How the volume reaches the guest: Firecracker creates drives only before boot and afterwards updates an existing one, so the golden carries an unused drive slot backed by a disposable placeholder, with no filesystem mounted on it and no outstanding I/O. billet already attaches cache volumes this way, through pre-declared `cacheN` slots. After restore, billet replaces that slot's backing store with the workspace volume through the existing-drive update, and the guest mounts it only after the replacement and its cache invalidation are proved. This is conditional on a dated probe.

Nothing billet carries from one workspace into another goes on the system disk.

**Only what does not depend on the checkout stays warm.** A process the golden warmed holds the golden's code, open files, working directories and filesystem watches, and none of that follows a checkout copied in later. So only checkout-independent services (the database, the cache, the queue) stay warm across a restore. Checkout-dependent processes start afresh from the workspace's checkout once it is mounted and finalised, unless a measured procedure proves that all of their checkout-derived state has been reinitialised from it: loaded code, open files, working directories and watches, but also configuration, environment and in-memory caches such as parsed templates. That list is illustrative, not exhaustive, and an incomplete or unknown proof means the process restarts. Readiness is judged after that.

**A golden is pinned to a compatibility fingerprint, and billet refuses a mismatch before loading.** Firecracker requires a restore on the software and hardware configuration a snapshot was taken on; that is a requirement on the integrator, not a refusal Firecracker promises to make. So every golden records a fingerprint (CPU model and configuration, host kernel, Firecracker build, guest kernel), and billet compares it with the host's before invoking a load; a mismatch, or a fingerprint it cannot read, refuses. A host whose fingerprint changes builds new goldens.

**A snapshot is authenticated, not only compatible.** Firecracker treats snapshot files as trusted input, and a compatible fingerprint says nothing about who wrote the bytes. Before any load, billet verifies an authenticated manifest that binds every component (memory, VM state, disks) to:
- its generation;
- its fingerprint;
- its deployment;
- its permitted scope (a golden's repository, or one workspace).

Only an authorised golden builder, or the custodian assigned to that workspace, may publish one. Missing, mismatched or unreadable evidence refuses the load.

The manifest is the control plane's record, not a signature (decided 2026-10-22, #508). A golden is published only by the node holding the lease the control plane admitted as that golden's build, and the node reports the evidence (the digests of the memory and VM state, the system disk, the fingerprint, the deployment, the scope and the builder's lease) over its authenticated node-wire connection, where the control plane records it in the ledger. Every restore command carries that record back, and the node refuses a snapshot that does not match it before claiming anything. The authorisation is therefore the control plane's admission, which is the proof billet trusts for everything else, and the node wire is its channel. Signing with a node's certificate was rejected because it proves which node signed, not that it was allowed to, and any enrolled node could then publish a golden every other node trusts; a separate signing key would add a key lifecycle for no authority the wire does not already carry. Inside one node the snapshot store, owned by billet and writable by no one else, is the trust boundary Firecracker's threat model assumes; a golden that moves to another node crosses one, and its files are digested again on arrival. A golden may be restored on another node only when that node's fingerprint is identical. The evidence (amended 2026-11-29, #508) is the scope the plane admitted, the host's fingerprint as a digest of its CPU and CPU features, host kernel, Firecracker build and guest kernel, and the digest of the published compatibility record's bytes, beside the deployment, the builder's lease, the system disk and the digests of the state and memory; the record's digest binds what no other field names, such as the guest's shape and the image it booted.

**A memory file is immutable and pinned while anything runs from it.** A restored VMM keeps faulting pages from its memory file for as long as it runs, so a consumed suspension's file is not expendable. Published memory files are immutable to the host and to every jailed process. Every loaded VMM pins its backing generation until there is positive proof the VMM is gone, and an unknown outcome keeps the pin. A rebuild or a new capture writes new files and never overwrites, truncates or repurposes a pinned one.

**A golden moves between nodes through its store, never from node to node** (decided 2026-11-29, #508). Nodes serve nothing outward, and a golden can be restored only where its system disk can be cloned, so the builder's node shares the memory and VM state into the Ceph cache pool beside the golden's disk, as RBD images labelled with their exact sizes and the deployment (only beside a disk that records the same deployment, and never over files another deployment shared), the compatibility record written last, and another node of the same cluster fetches them. Before it copies anything, the fetching node reads the record from the store and holds it to the evidence: the record's digest, this deployment, a fingerprint this host gives for the image, and file sizes within what a capture copies. It then copies them held to those sizes as they arrive, digests them against the evidence, and publishes them as a capture publishes. The unit that shares is the cluster and pool, which a node reports (`StoreID`), not the site: on AWS metal each host runs a Ceph of its own (ADR-030), so a golden captured there never leaves it. The plane places a restore or a fetch only on a node whose store and fingerprint equal the golden's.

**A golden is removed in an order that never strands a fork** (decided 2026-11-29, #508). A node's copy is made unrestorable first: its directory is renamed to a name no restore can name, and the store synced, before its files are unlinked. A fork already restored keeps its hard link to the memory file, which is the inode, until its jail goes. In the store, the shared files go first, while the labelled disk still proves them this deployment's; then every generation of the golden's disk is removed, which moves one a clone still reads to the snapshot trash; then the disk goes to the RBD trash, because `rbd rm` refuses an image whose removed snapshot has linked clones. The trash purge deletes the disk once no fork reads it. All of this was measured on the reference cluster in 2026-10 and 2026-11. The permission to reclaim a golden from the store is the ledger's proof that nothing names it and no node will restore it, never a node's view. The store refuses to reclaim a golden whose recorded deployment is not the one asking, because several deployments can share a pool. Amended 2026-11-30: a reclaim also refuses a golden its store still sees in use, a disk anything still watches (its builder; a fork puts no watcher on its parent, measured) or a builder's root disk back in the pool, and it retires the golden's name before it removes anything, so no golden is ever published under that name again and the trash purge, which may finish an interrupted move by name on any node, can never take a newer one; a retired name is read from the retirement key and the trash both. A reap of image generations keeps one a live golden in any pool is cloned from, because the golden resolves its kernel through that generation's pairing, and a reap and a publication take a short lock of their own in the image pool, handed to a capture whose guest waits paused, so neither can overtake the other.

**The barrier's first half is a hold the agent reaches before anything per-lease** (built 2026-11-29, #508). A golden is built from a microVM launched as a golden build: it is given no registration, cache session, mirror authority, terminal or network policy, and its agent holds right after it reads the metadata contract. The node captures it only once it has answered at that hold over vsock, and refuses to capture any other microVM. A restore puts the fork's own metadata in place, resumes it, and only then releases the hold; a released guest goes on answering that it is released, so a node that lost the answer hears it again, and a fork that never says so is unwound. The golden declares every cache drive slot as an empty placeholder, which a fork's caches attach through once it runs. Every per-lease value the agent then reads is the fork's, the registry mirrors and their authority among them, and nothing per-lease ran in the golden: dockerd first starts after the mirrors are configured. Making a fork unique before it runs (the reseed, the clock, the regenerated identity) is the barrier's second half, built by #938 below; a restore still takes trusted work only.

**Nothing in a warmed stack is trusted to be unique, so nothing runs until it is made so.** Firecracker's documentation calls resuming one state more than once insecure: identifiers, seeds, the entropy pool and any token in memory are replicated into every restore, VMGenID reseeds only the guest kernel, and userspace can run before the reseed lands. So:
- **Before capture:** every application process is stopped at a restore barrier the guest agent holds, the guest's network is down, and the golden holds no credential, key or token of any kind.
- **After restore:**
  - the barrier holds until the agent has proved the kernel reseeded from the VMGenID notification;
  - the guest's wall clock is made current before anything trusts it. Sampled forks restored about a minute after capture were 64 to 75 s behind the host, and an aged golden or a long suspension would start TLS and credential checks in the past. The mechanism (measured):
    - the golden boots with `clocksource=kvm-clock`, and every load passes `clock_realtime`, on a host with a TSC clock source and Linux 5.16 or later;
    - a fork restored more than a minute after capture was then within 0.02 s of the host, whereas with the guest's default `tsc` clock source the option changed nothing;
    - the agent still checks the clock against the host time in its MMDS document, and an unknown or wrong result holds the barrier (amended 2026-12-01, #938: against the node's time on the hold's own line, which the barrier also sets the clock to, below);
  - the agent then regenerates per-fork identity (machine id, host keys, hostname, the Docker daemon's identity). `boot_id` was identical in the base and every sampled fork (measured), so nothing may rely on the inherited value to tell forks apart;
  - only then do services start.
- **Services:** a service with clone-sensitive state (a database's system identifier, a TLS server or client session, a persistent random seed, a cached token) is reinitialised through a procedure measured for that service, or is not in the golden at all and starts fresh after restore.
- **No guess:** a golden whose services include one billet cannot classify is refused at publication.

**The barrier, as built (#938, 2026-12-01).** It runs inside the hold, before the release, so a node that loses an answer is never left with a fork it cannot tell from its golden:
- **The node asks before it releases.** Once the fork runs with its own metadata, the node writes `unique` and its own time on the hold's vsock. The fork, still held, makes itself unique and answers `unique`, the digests of its new machine id, SSH host keys, hostname and Docker identity, and the revision of the barrier it ran; or `not-unique` and a reason from a closed set. A golden runs the barrier of the billet that captured it, in its memory, so a proof that names no revision, or one below what the node requires, is refused for good and the golden must be captured again. The node then asks the fork for its clock (below), records the proof beside the fork's resources, and only then writes `release`. The hold answers only the host's CID, so nothing in the guest reaches it over vsock's loopback. A guest told `release` before it proved itself stays held, so a node that never asks, an older one among them, never runs a fork that holds its golden's identity. A refusal is final wherever in the exchange it is read, and so is a fork that answers `released` to the question; no answer within the barrier's bound (two minutes for the guest's work, a little more for the node's exchange) leaves the fork held, and its node unwinds it, as it does a fork whose restore was abandoned while it proved itself, or before its release was written. The guest runs its barrier once and keeps what it ended in, a refusal too: a barrier that refused may already have changed the guest, and run again it would start from that, not from the golden.
- **The reseed** is proved from the kernel's log: the barrier is made when the hold begins, in the golden, and keeps the sequence number of the log's last record; a fork passes only on a `random: crng reseeded due to virtual machine fork` record of the kernel's own (facility 0, which a process writing to `/dev/kmsg` cannot claim) after it, and a golden whose hold read no record is `unfit`. Measured on the 6.1.155 guest kernel, it was the first record after the hold's in every fork.
- **What runs** is read from the cgroup hierarchy, not from systemd's unit states, by each cgroup's path, and a unit is known only where systemd puts it (systemd's scope at the root, a service in `system.slice`) and only when systemd names that very cgroup as its own: every unit with a process in it, a oneshot that left a daemon behind and a unit still starting among them, and any process in a cgroup no unit names, which no table knows. A view that shows neither systemd nor the agent is not the guest's, and is refused. The hold answers nothing until `systemctl is-system-running --wait` says the boot ended `running` or `degraded`, because services the image enables go on starting after the agent holds; a boot it cannot prove finished is `unfit`. A golden running a unit the barrier has not been measured against (measured over 24 goldens of the reference image) is `unfit` and never captured, and so is one whose snapd made a key of the device's own, which nothing replaces.
- **The identity** is regenerated from the kernel's reseeded random: a new machine id, written to `/etc/machine-id` and to D-Bus's own copy where that is a file rather than a link to it, and read back from both (a layout it cannot make one id is refused); a hostname from the machine id (`billet-` and its first twelve digits), in the kernel, `/etc/hostname` and every name `/etc/hosts` gave the old one; new SSH host keys of each type the image carried (`ssh-keygen -A`), each replacing a private key that is a file with one name (a link or a second name would keep the golden's on the fork's disk), each proved a whole pair by deriving its public half from the private key, and none of them, by its key material and not its comment, one of the golden's; and a new Docker engine id, under the root Docker's configuration names, written before dockerd first starts in the fork. An SSH server told of a host key anywhere else, or reading a configuration the barrier does not, and a Docker engine whose unit names a root or configuration of its own, are refused: the barrier would make new what they do not use. The reference image baked both its host keys and its engine id, so every guest of it, a cold boot's included, shared them. Each digest must differ from the golden's, or the fork is refused.
- **The clock** is set after the identity, and after the bus and systemd are the fork's, so the timers a step fires start as the fork, on the fork's bus: the production golden boots on `tsc`, because `clocksource=kvm-clock` was given only to the snapshot-start experiment's goldens, and a fork restored there was 34 s behind its node, which `clock_realtime` does not correct on `tsc`. The barrier carries the node's time forward on the guest's monotonic clock and sets the wall clock to it when it is more than a second away. The node then asks for the fork's clock in a short exchange of its own, after the barrier, and refuses one that does not lie between its asking and the answer, within a second; an exchange that took longer than that, or during which the node's own wall clock stepped, tells nothing and is asked again. A clock sampled once as the proof was written would pass a fork as fast as the proof was slow to arrive. This replaces the MMDS document as the host time the clock is judged against.
- **Every service starts again** on the fork's identity, except the agent the barrier runs under: the system bus first, so the rest connect to the fork's own bus, then systemd re-executed and asked over the bus for its machine id (its re-execution's exit status is not the proof), both before the clock steps; then the rest, each proved running again, and every one proved still running once the sweep below is done. Each unit's whole cgroup is killed before it starts again: a restart signals only the main process where the unit says so (cron's and containerd's `KillMode=process`), and what it left could fork children that hold what it held. A service whose work in the golden means nothing in a fork is ended instead: one started on demand from a socket (snapd, podman's API), and a boot job that exits on its own (dmesg's copy of the boot's kernel log). It is ended by its cgroup's `cgroup.kill` once its stop is asked for, because snapd's graceful stop waited past the 30 s the barrier gives a command, on what the golden had it doing (measured with five and ten forks at once), and any next start is the fork's. The barrier then sweeps every cgroup, the root's own processes among them, for a process that started before the identity was the fork's, by its start in ticks since boot, which a restore does not move, counting the mark's own tick as the golden's: one in a unit it started again is killed, through a descriptor that pins it, and one anywhere else refuses the fork; only the kernel's threads, systemd, re-executed in place, and the agent are left. A process outside those units that started before the bus and systemd were the fork's refuses it too, since it was told theirs; a unit a timer or a socket started after that is the fork's. A cgroup still there whose control file cannot be found is not taken for one that is gone. sd-bus services answer `Peer.GetMachineId` from a copy they keep, and the bus daemon tells every client a server id it chose at start: measured after the barrier, logind, systemd and hostnamed each answered the fork's new machine id, and every fork's bus id differed from the golden's and from each other's.
- **What is proved** is written to `/run/billet/unique` for what starts after the release to read, once the identity is read again as the services left it, and each part of it proved again where it is kept (both machine-id files, `/etc/hostname` and the kernel's name, each SSH key a whole pair of one name), and a device key and the barrier's own bound are judged again (a marker written past the bound is taken back): present only on a fork that passed. It is in the guest's memory, which a capture keeps, so the hold removes it when it begins: a guest is captured only at its hold, a suspension's capture included, and every restore finds the marker only once its own barrier wrote it.
- **What it does not establish:** the kernel's `boot_id` is the golden's in every fork (measured), and nothing in the guest can change it, so nothing may tell forks apart by it. The agent itself, and what it started, run on from the golden: billet's own, blocked on the barrier, reading nothing of the machine's. A fork restored onto the shared bridge keeps its golden's MAC and address, which is why ADR-017 gives every workspace a namespace of its own (#510): no job is restored from a golden today, and #976's restores go through one.

A fork now takes 3 to 9 s from the node's request to running, alone or ten at once, and once 16 s in twelve runs, against about 0.6 s before the barrier (measured, [workspace snapshots record](../records/workspace-snapshots.md)).

TLS for previews terminates at the edge, so no fork serves with a private key a golden held.

**Every load follows one sequence, a suspension's included.**
1. Logging and metrics are configured on the fresh VMM before the snapshot is loaded, because they are not in a snapshot and Firecracker accepts that configuration only before load.
2. The snapshot is loaded paused.
3. Current, authorised MMDS data is installed (identity, a freshly minted repository token, the model-credential source, the task), since the MMDS data store does not survive any load.
4. Only then is the VM resumed.

A fork gets a new identity; a resumed suspension keeps its own but still gets fresh credentials and metadata. A missing or unknown step refuses the resume.

**A fork's network is its own namespace.** A restored guest keeps the address the golden had, so every workspace runs in a network namespace of its own, reached from the host through a veth pair and NAT, following Firecracker's network-for-clones recommendation. The tap inside it need not carry the golden's name: `network_overrides` on load points the interface at whatever tap billet allocated, and that was measured to work. `vsock_override` likewise gives each fork its own socket path. Egress is an allowlist per workspace, on top of the deny rules the host already applies to guests. Ingress is denied too, and the host enforces both:
- no new inbound connection reaches a workspace's services except one the authenticated relay opens, to a port explicitly permitted for previews;
- other workspaces and peers on the physical network cannot reach those ports directly;
- the guest cannot alter this policy, and missing or unproved enforcement refuses the launch.

Firecracker's network-for-clones example forwards freely and disclaims its own security, so it is followed for addressing only.

How billet enforces that (#510, measured; see the [workspace snapshots record](../records/workspace-snapshots.md)):
- **The namespace:** the node makes it and holds a handle on it until the VMM joins it through the jailer's `--netns`, so a node that dies first leaves nothing, and it is gone once the VMM is and nothing of the node holds it. It is never a named namespace: the node runs under `ProtectSystem=strict`, and a name is a mount that would outlive the guest.
- **Addressing:** the guest's tap inside carries the golden's gateway address and hardware address, recorded from the bridge and its DHCP lease when the golden was captured. A veth joins the namespace to the host, its /30 taken from `node.firecracker.workspace_network` by the guest device's index. Traffic leaves the namespace under the address of its end of the veth, and leaves the host masqueraded.
- **The guest's address lives:** the namespace answers the guest's DHCP itself, granting only the golden's address to the golden's hardware address, because the bridge's server, which granted it an hour's lease, is out of reach.
- **Egress:** the workspace's list is on the host's end of its veth, through the egress package's resolver for it. The host offers a workspace nothing of its own but that resolver and, by the storage mark its own chain sets (#513), its storage network's daemons, because the host role's guard judges bridges and a veth is none. The deny rules the guard applies to bridge guests are therefore applied by billet's own rules to a workspace. No workspace sends a packet into a private, shared or link-local range (10/8, 100.64/10, 169.254/16, 172.16/12, 192.168/16, the role's defaults for its guard) whatever its list names. The workspace's own chain refuses it at once and counts it as that workspace's refusal. The host's rules drop every such packet behind that, so a connection opened before they were in force ends when they are. An operator's change to the role's `billet_guest_denied_ipv4` does not reach a workspace. A workspace is always listed, and the bridge's resolver refuses private answers (`stop-dns-rebind`). The guard's caps on what guests send off the host (SMTP, connection and packet rates) do not yet cover a workspace's veth.
- **Ingress:** the host refuses every new connection toward a workspace's veth, whether it is forwarded from another workspace or the physical network or comes from the host's own processes. Inside the namespace, only a connection opened from a socket made in it reaches the guest, and only on a permitted preview port. Making such a socket takes a privilege only the node has, and the node makes one only for the relay (`DialWorkspace`).
- **Refusal:** the host's rules and the namespace's are each proved in force from the kernel's own listing before the VMM starts. The host's are proved before anything is claimed and applied once more last before the jailer. They are also applied at every sweep with a workspace running, because the proof counts rules rather than reading them, and that sweep judges the routes again. These are refused before anything is claimed:
  - a golden that recorded no network, or whose subnet the namespace could not recreate;
  - a range overlapping a route the host has in any table, or a catch-all a policy rule looks up before the main table;
  - a node whose egress host is not ready.

  A list that cannot be applied is refused when it is attached, and the launch is unwound.
- **Not covered yet** (beyond the guard's caps above):
  - A refusal the host answers from one of its own addresses can leave by a per-card table chosen by that source address, instead of down the veth. The workspace's connection then times out rather than being reset.
  - The host's tables stay after the range is removed, until the host's next restart or a range set again replaces them.

### Suspension and forks of a running workspace

**A suspended workspace is private, and it is never a source for anyone else.** A running workspace's memory holds its owner's repository token and model credentials, so a suspension snapshot is confidential user state, bound to one deployment, one owner and one workspace. It is never a golden and never the source of a fork. It lives in storage only its node and its owner's restore can reach, and a resume is authorised the same way as attach.

**A suspension is captured behind the same barrier a golden is.** Before the VM pauses:
- the agent process exits, and the credential home's writes are drained before its unmount completes, so a restore never continues using that mounted client. This does not erase credential bytes from guest memory: freed pages can still hold them, so every suspension generation remains credential-bearing confidential state, as above;
- every application process is parked behind the guest agent's restore barrier, and its external traffic is blocked.

If preparation fails at any step, the suspend is refused and billet undoes what it did:
1. restores the home and the network;
2. restarts the agent;
3. releases the barrier only once those steps are proved. After restore, applications stay parked until the clock is corrected, the home is mounted again and the network is restored; an unknown result holds the barrier. A resumed suspension keeps its own identities, because it is the same workspace continuing, so golden-fork identity regeneration does not apply. Restore mounts the current home and starts a fresh agent process, which continues its session through the agent's own mechanism.

**Durability is proved before the VMM stops.** A suspend, behind that barrier:
1. pauses the VM;
2. writes a recovery generation (memory, VM state, the system disk and the workspace volume, as one consistent set);
3. durably records that the generation is complete.

Only then is the deployment-owned VMM stopped, through the existing pid proof and SIGKILL path, and capacity is released only on positive proof the VMM is gone. A generation becomes eligible for restore only once its source VMM is proved gone and unable to execute further.

If the generation fails, or billet cannot tell whether it is complete, billet follows a recoverable abort:
1. It durably and exclusively marks the generation unusable for restore, under the same fence restore claims use.
2. It resumes the original VMM.
3. It restores the credential home's mount and the network.
4. It recovers the vsock connections that the snapshot attempt reset.
5. It restarts the agent.
6. It releases the application barrier only after all of that is proved.

Any unknown outcome keeps the capacity and reports the workspace as needing recovery, never as running.

**A suspension generation runs at most once.** Firecracker warns that executing one state twice duplicates it even when the two runs are sequential, and that includes the original VM continuing after its own snapshot is restored. So a resume first takes a durable, fenced claim on the generation, and only then loads it. Once execution may have begun, the generation is never loaded again: recovery reconciles that incarnation, even after it stops. A lost acknowledgement or a restart between any durable decision and the VMM action that follows it therefore never runs the captured state twice.

**A suspended workspace pins its configuration.** A resume needs the fingerprint the suspension was taken on. A configuration stays pinned while any live VMM uses it or any eligible suspension generation depends on it, and resuming does not release the pin, because a restored VMM still runs on the configuration it was taken on and its next suspension needs that configuration too. Retirement requires positive proof that every dependent VMM is gone and no eligible generation remains. Discarding a dependency takes the owner's explicit fallback or deletion. The fallback is a new workspace from a current golden with the old workspace volume attached after the barrier. It is an exclusive transition under the workspace's restore fence. Before the volume is transferred or attached, billet proves that every previous VMM incarnation that could reach it is gone and that its outstanding storage I/O is drained. A live incarnation is stopped through the deployment-scoped pid-proof path under the owner's explicit fallback request, and missing or unknown proof keeps ownership and capacity where they are and refuses the attachment. Also before the volume moves, billet durably makes every old suspension generation ineligible for restore and transfers exclusive ownership of the volume to the new workspace, and an unknown outcome permits neither the attachment nor a resume. That volume is treated as crash-consistent: it is mounted only after its journal is recovered. It keeps the checkout and loses process memory and anything the old system disk held, the database's changes included. Rebuilding a golden never replaces a workspace's own snapshot.

**`fork` is a new workspace for the same owner with a copy of the source's checkout files.** It restores a current golden like any create, then copies the files of the source's checkout into the new workspace volume, file by file. The source is an immutable view of the checkout, captured while every writer to it is quiesced, so a commit or rewrite in progress cannot produce a repository whose refs name objects that were never copied. The new workspace stays behind its barrier until the copy is complete, and an incomplete or unreadable copy is never published. It does not clone a block device, so unallocated filesystem blocks do not come along. Deleted content still held in a live file does: git objects, reflogs and anything else the checkout keeps. The same-owner restriction covers that. It never copies memory, the system disk or a credential home.

A guest-controlled volume is never parsed by the host kernel. Mounting it, recovering its journal, validating it and walking it all happen inside a microVM, never in the host kernel or a privileged host utility, because guest root can shape filesystem metadata to attack whatever parses it. The host only carries bounded file records between the two VMs, and the destination applies them.

The traversal is confined to the checkout through verified directory descriptors, following billet's rule that privileged operations go through a descriptor, never a pathname:
- it never follows a symlink, crosses a mount point or opens a special file;
- symlinks are copied as their link text;
- no source inode is shared with the destination;
- a path replaced while the copy runs cannot lead outside either root.

Git metadata that points outside the checkout is refused: a `.git` file, a `commondir` or an object alternate never authorises traversal outside the source view. Before a fork is published, billet proves that its git metadata and every object its refs need are inside the copy. A linked worktree or an alternate store must first be materialised into the confined view.

No code from the checkout runs during a fork. Git validation, materialisation and branch creation never run on the host. They run inside the destination microVM as the workspace user, after the identity and reseeding checks, with:
- a clean environment;
- allowlisted configuration (no `core.fsmonitor`, no `core.hooksPath`);
- repository hooks and executable helpers disabled.

Nothing the checkout controls executes before the barrier releases.

The fork gets a branch of its own. After the copy, and before the barrier releases, billet creates and checks out a fresh branch at the copied HEAD, keeping staged and unstaged changes, and removes any inherited push configuration that targets the source branch. Failure leaves the fork unpublished.

Whatever the source's agent wrote into its checkout, a token in an untracked file included, comes along, which is why a fork belongs to the same owner only. The new workspace gets its own identity and its own repository token.

### Access

**Previews and attach need no new externally reachable listener on a node host.** The node initiates authenticated relay connections to the control plane and serves nothing outward. Attach is a terminal the guest agent serves over vsock, relayed node to control plane on a multiplexed stream beside the long-poll. The sampled snapshot-and-resume sequence closed an established vsock connection, so the design requires the agent to reconnect after every restore and the relay to treat a reset as normal. Previews are HTTPS requests to the control plane's edge, routed to a workspace and down the same stream to the fork's address inside its namespace.

**Every request is authorised for the workspace it names, not only authenticated.** Every preview request, attach stream, resume and MCP call authenticates the caller and authorises that caller against the destination organisation, workspace and current assignment before a relay opens. Missing, unknown or unreadable authorisation refuses. The edge consumes billet's session cookies and authorisation headers and never forwards them into a guest.

**Authorisation lasts as long as it holds, not as long as a connection does.** Every relay stream (an attach terminal, a preview WebSocket, a long-lived request) is bound to its authorisation grant and to the workspace's assignment generation. Revocation, the grant's expiry or a change of assignment ends the stream, and forwarding continues only while authorisation is current; an unknown result stops forwarding. Closing a relay neither stops the workspace nor releases its capacity.

**A browser cannot be made to send a command.** A preview is application content its owner's browser runs, so being signed in and owning the workspace does not prove a request was intended:
- every cookie-authenticated mutation validates `Origin` and carries a session-bound CSRF token;
- a preview's session is scoped to its own workspace and cannot authorise any control-plane operation;
- an attach upgrade validates `Origin`;
- MCP clients authenticate with scoped bearer tokens, never ambient cookies, and those tokens are never handed to preview content.

Only the start of sign-in is anonymous. Every other public request carries the authentication its endpoint specifies: MCP accepts scoped bearer tokens and refuses session cookies.

**Each workspace has its own origin, never reassigned.** A reused preview hostname would carry a browser's cookies, storage and service workers from one workspace into the next. So every workspace's preview hostnames are unique to it, on a domain that serves nothing but previews (on the Public Suffix List, so one workspace's origin cannot set cookies for another's). An application whose OAuth provider needs a redirect URL registered in advance points it at a fixed callback on billet's edge, which binds the callback to the user, the workspace and its assignment generation and forwards it to the workspace's own origin.

**The edge is a new public listener, and this record is what permits it.** Today billet's HTTP views stay behind the loopback or mTLS listeners (#28), and a browser can present neither. Accepting this record revises that rule for exactly these public, authenticated endpoints of the control plane:
- the sign-in flow;
- the preview edge;
- the OAuth callback broker;
- the MCP endpoint;
- attach, which requires control-plane authentication, workspace authorisation and an allowlisted control-plane `Origin`, and which a preview session can never authorise.

One more public endpoint of the control plane stands beside these, permitted by [ADR-038](adr-038-ssh-attach.md) rather than by this record: the SSH gateway (`server.ssh_gateway`), off unless configured, through which the user who triggered a job on a tier with `debug.ssh` reaches that job's VM with a key their GitHub account lists. It authenticates every connection by that key and GitHub's record of the run attempt, serves a terminal and nothing else, and reaches the guest through the same stream a node dials back, so nodes stay outbound-only.

Everything else stays where it is. A team that wants all five private puts the control plane behind its own network. (2026-11-29: [ADR-035](adr-035-control-plane-api.md) permits the edge itself, off by default and served by the controller, for the sign-in flow and a sixth endpoint, the HTTP API; the other four join that listener when this record is accepted.) An MCP client that connects from its own cloud cannot then reach the MCP endpoint, which the team accepts or exposes alone.

**Workspaces are trusted-only and Firecracker-only.** The code in a workspace is written live by an agent and pulls dependencies from the internet, and a person attaches to it, so it needs the jailer's boundary and a trusted classification. A workspace is refused on a backend or tier that cannot give both. Attach is never offered on an untrusted tier, which is also #28's rule for SSH into a job.

### GitHub and model credentials

**Repository access is a separate GitHub App, and the App alone entitles no one.** A runner App holds only what registering runners needs, and billet refuses an installation holding a permission it did not request, in both directions. Workspaces need `contents: write` and `pull_requests: write`, so they use an App of their own per target, created and verified the same way, rather than widening the runner App. Before creating a workspace, and before minting or renewing its repository token, billet proves that the workspace's owner may write to that repository under the target's policy; the installation covering a repository says nothing about who may use it, and could-not-tell refuses. The same check applies to the golden a workspace starts from and the data it carries. Tokens are scoped to the one repository, short-lived, and delivered through MMDS, never argv. *Measured (2026-11-30, [workspaces App record](../records/workspaces-app.md)):* an installation token holding only `metadata: read` answers every read the proof makes (`GET /user/{id}`, the repository, and the collaborator-permission endpoint), so the workspaces App holds `metadata: read`, `contents: write` and `pull_requests: write` and nothing more; a stranger on a private repository is answered `permission: none`, not 404, and only `admin` and `write` prove.

**The agent's model credentials are the user's own, and billet never handles a sign-in credential.** A workspace runs the agent's binary unmodified. A user either authenticates with their own API key or cloud-provider credential (delivered through MMDS to a key helper), or signs in to their own subscription through the agent's own sign-in flow. For the latter, each user has a home directory on a shared filesystem with proved concurrent-client semantics (CephFS is the candidate, since the nodes already run Ceph), mounted into that user's workspaces only. Isolation between users is enforced by the storage service against a client the guest controls, never by a mount path or a guest uid:
- any storage credential inside a workspace authorises only its owner's home;
- for CephFS, both the MDS path and the underlying RADOS access are restricted;
- a node-wide storage credential never enters a guest;
- missing or unproved isolation refuses the mount.
- **How it's used:** the agent writes its own login there, as several sessions on one laptop share one home, and billet never reads, copies or special-cases it.
- **Never a snapshot:** it is never an ordinary block filesystem mounted by two guests. Its storage is outside every recovery generation and every fork, and it is unmounted before a suspension is captured, so a restore never resumes a stale client session. (Bytes it once held may still be in a suspension's memory; that is why a suspension is confidential.)
- **Never in a golden:** it is never part of a golden, and the agent starts after a restore, so a golden's memory holds no credential.
- **What enforces it (measured 2026-11-30, [credential homes record](../records/credential-homes.md)):** each home is a subvolume in its own RADOS namespace, and its key's caps are exactly an MDS path, an OSD namespace and a read-only monitor cap, which the node reads back and refuses to hand out otherwise. The namespace must name the home's group, which Ceph 20's volumes module does and 19's does not: on 19 one group's identity could be given a key to another group's home (measured), so homes need Ceph 20 or later. The node provisions homes with an identity whose caps reach only the volumes module's subvolume commands in one group, `authorize` only for its homes' keys (without that, it was handed `client.admin`'s key, measured) and the `auth get` of keys it minted; its caps cannot require namespace isolation, so each deployment's homes need a CephFS volume of their own, which every provisioning proves. The key reaches only that guest's metadata, never the ledger or the node wire.
- **What revocation does not end:** the volumes module evicts by the root a client reported, so a session mounted on a directory inside the home, and a RADOS client's tickets, outlive a key's revocation until the guest is gone or the tickets lapse; an owner's key is revoked after their workspaces are destroyed.
- **What does not bound it:** a subvolume's quota is enforced by its client, the guest, and raw writes pass it (measured), so a home's storage is bounded by the homes data pool's quota, all homes together, and one owner can fill it for every owner. A per-owner bound belongs to storage admission (#516).
- **How it is reached:** a guest is denied every internal address by the host's guard, so a guest carrying a home has a rule of its own marking its packets to the cluster's public network on Ceph's ports, and the guard admits that mark and nothing else of it; a node refuses to give a guest a home on a host whose guard does not.

**A Bedrock credential is minted by assuming the owner's own role.** The control plane assumes the role an owner names, for an hour at most (STS's ceiling when the caller is itself a role), with an external id billet derives from the deployment and the owner and the caller cannot choose. The owner's role requires that id, so an owner who names another owner's role is refused by that role: the confused-deputy guard AWS describes for a third party acting for many principals with one credential. A node replaces a running workspace's credential before it expires with a merge into its metadata, and the guest's key helper reads it fresh on every call.

**Agents reach billet through MCP.** The control plane's MCP endpoint offers tools to create, list, fork, inspect, suspend and remove the caller's own workspaces, each call authorised as above.

## Measure before accepting

Each is a probe on the reference Firecracker host, recorded here with the Firecracker version, the guest kernel and the date:
- **Speed and memory:** *mechanics measured:*
  - load takes 4 to 5 ms;
  - a fork's agent answers 31 to 38 ms after its process starts, and 10 concurrent forks take 0.52 s;
  - each fork dirties about 11.5 MiB, and 10 forks were 227 MiB PSS together.

  Still to measure: the time from a create request to a healthy application stack at 1, 5, 10 and 20 concurrent workspaces.
- **Reseeding:** *partly measured:*
  - the guest kernel billet ships binds Firecracker's VMGenID device, and kernel random samples differed in 10 of 10 forks (that VMGenID caused the reseed is not established);
  - a userspace RNG seeded before capture returned the same value in every fork, which is the case the barrier exists for.

  Still to measure:
  - the restore barrier holds every application process until the guest kernel reseeds from VMGenID;
  - the reseed is observable to the agent;
  - each service in the reference golden either reinitialises its clone-sensitive state by a named procedure or is excluded.
- **MMDS and configuration:**
  - *measured:* logging and metrics configured on a fresh VMM before load are accepted (`204`), and after load both are refused with `400`;
  - *measured:* the MMDS data store is `{}` after a paused load and accepts a document before resume;
  - a suspension restored after its previous repository token expired runs with a fresh one.
- **Integrity:** a substituted component, a mix of two generations and a bundle from another deployment are each refused before load.
- **Pinning:** *the mechanism measured:* replacing a running fork's memory file by rename leaves the fork intact, and truncating it in place ends its VMM within a second. Still to measure: billet's own rebuild and cleanup leave running workspaces intact.
- **Storage admission:**
  - create, fork and suspend at the storage limit are refused without touching existing work;
  - a running guest filling its disks or its home stops at its reservation;
  - repeated golden rebuilds while older goldens stay pinned are refused before compute or storage is overcommitted.
- **Fresh code:** with the golden, the source workspace and the fork each answering with a distinguishable response (an uncommitted change in the source included), each workspace's preview serves its own checkout.
- **Revocation:** revoking access while an attach terminal and a preview WebSocket are open ends both.
- **Network:**
  - *measured within the namespace:* the baseline forks used the golden's tap name and address and answered HTTP; a separate fork answered HTTP through a differently named tap selected by `network_overrides`;
  - *measured (2026-11-30, #510):* through billet's provider, two forks of one golden ran at once in namespaces of their own with the same address. The relay reached each one's preview port and no other. A connection from another workspace, from a peer routed to the workspace range through the host, and from the host's own process each failed, and the host's own rules counted the latter two.
- **vsock:**
  - *measured:* a new connection to the guest's vsock listener was answered after a snapshot and resume. Still to measure: the listener works after a restore with an updated guest CID;
  - *measured:* in the sampled snapshot-and-resume sequence, the next read on an established vsock connection returned end of file;
  - the agent and the relay recover it.
- **The memory file in a jail:** *measured.* A hard link into the chroot, root-owned and mode 0444 as the kernel is, restores under the jailer, and the jailed uid can read it but not write it. A golden's memory file reaches a jail that way. A suspension's is confidential, so it needs a mode only its own VM can read; that is still to be measured.
- **Compatibility:** a golden with a mismatched or unreadable fingerprint is refused by billet before load, and a matching one restores.
- **Clock:** *measured:*
  - without a mechanism, forks restored about a minute after capture were 64 to 75 s behind the host;
  - with a `clocksource=kvm-clock` guest and `clock_realtime` on load, a fork was within 0.02 s after more than a minute.

  Still to measure: the same after a long suspension and an aged golden (hours to days), and the agent's check holding the barrier when the clock is wrong.
- **Disks:**
  - replacing a restored golden's placeholder slot with a workspace volume through the existing-drive update works, covering device sizing, cached reads and writes and repeated restores;
  - an old workspace volume mounts after journal recovery for the fallback.
- **Fork:**
  - a file-level copy of a checkout carries the files and none of the volume's unallocated blocks, while content retained in git objects and other live files is present, as stated;
  - with commits and file rewrites running in the source, the copy is a consistent repository;
  - a symlink pointing out of the checkout, a special file and a rename during the copy all fail to escape either root.
- **Home isolation:** *measured with one owner's key and nothing else, on Ceph 19.2.3 and 20.2.0 (2026-11-30):* another owner's home, the group and the volume's root are refused through the filesystem (`ceph-fuse`, the MDS's enforcement), and another owner's objects, the data pool's other namespaces and the metadata pool are refused through RADOS. Still to measure: the same from a workspace guest's own kernel client.
- **Aborted suspension:** after a failure during preparation and during capture, the workspace is usable again (home mounted, network up, agent running, applications released) or reported as needing recovery.
- **Fork executes nothing:** an executable `post-checkout` hook and a `core.fsmonitor` setting in the source run neither on the host nor in the guest during finalisation.
- **Fork git integrity:** a linked worktree and an alternate object store in the source are either materialised or refused, never left dangling; the fork is on a fresh branch with no push configuration targeting the source.
- **Shared home:**
  - two workspaces of one user share the home concurrently;
  - suspending one (agent stopped, writes drained, home unmounted) and resuming it while the other writes, and while the other rotates the login, loses nothing and rolls nothing back.
- **Suspension barrier:** with an application busy at the moment of capture, a resumed suspension runs none of that application's code before the clock is corrected and the home and network are back.
- **Suspend and resume:**
  - a suspend writes one consistent generation of memory, VM state and both disks;
  - **process crashes:** a crash of the billet node or controller process, injected at every suspend step while the host and VMM survive, leaves either the original VMM or a complete generation;
  - **host or storage failure:** an acknowledged suspension stays recoverable, and an interrupted, unacknowledged one may lose volatile state but is never reported complete;
  - **at most once:** a resume whose acknowledgement is lost, and a restart in the middle of a resume, never load one generation twice;
  - **fallback versus resume:** a fallback racing a resume, and a fallback after a completed resume (the old node unreachable with its VMM still alive included), with a crash at each step, never leaves the old volume attached to two workspaces or a generation restorable after its volume moved;
  - **pin survives a resume:** resume, then an attempted retirement of its configuration, then suspend again, then resume, all work;
  - **between decision and action:** a crash between every durable decision and the VMM action it permits, a failed suspend's invalidation and the original's resume included, never runs one captured state twice.

## Rejected

**A cold boot per workspace.** It is what a job does today and costs minutes, which is the problem being solved.

**Containers as the boundary.** billet's threat model treats a docker container as no boundary at all, and a workspace is code an agent writes live, with dependencies from the internet and a person attached.

**Widening the runner App.** It would give every runner deployment a code-write grant it never uses, and remove the two-way permission check that catches an App pointed at the wrong job.

**An inbound port on a node, or a third-party tunnel in the product.** The first is the one property billet's node wire was built to avoid. The second makes a workspace depend on an account the operator may not have.

**Fixed preview hostnames reused across workspaces.** They would make OAuth registration simpler and carry one workspace's browser state into the next.

**Suspending or deleting on a timer.** Time warns; its owner decides.

**Forking by cloning a running workspace's memory or disks.** Memory would duplicate the owner's live credentials and every identity the source holds. A block clone would carry deleted contents and service identities. And a golden's restored memory over another workspace's disk risks corrupting it.

**A credential home on an ordinary block volume.** Several workspaces use it at once, and a snapshot of one would roll back the others.

**A new version-control system.** The pain a workspace removes is running the application, not storing its history, and every tool an agent and a reviewer use already speaks git.

**Capturing the agent's subscription token to provision workspaces.** It would make billet the holder of a credential it may not hold; the user signs in through the agent's own flow instead.
