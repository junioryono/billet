# Credential homes

What Ceph, Firecracker and the guest firewall actually did for the facts [ADR-017](../decisions/adr-017-workspaces.md)'s credential homes rest on (#513), measured on 2026-11-30 on the shared Linux test host (Ubuntu 24.04, kernel 7.0.0-1014-aws, nftables 1.0.9). The clusters were throwaway single-node Ceph 19.2.3 (squid) and 20.2.0 (tentacle) clusters, each a monitor, a manager, one BlueStore OSD on a 20 GiB file and an MDS inside a container of its own, with no orchestrator. Nothing of the host's own configuration was changed, and the host's kernel CephFS client was not loaded, so the filesystem side was asked through `ceph-fuse`, which meets the same MDS enforcement a guest's kernel client does.

## Ceph's volumes module and cephx

| Question | 19.2.3 | 20.2.0 |
|---|---|---|
| `fs subvolume authorize`, `deauthorize` and `evict` exist | yes | yes |
| What `authorize --access_level rw` writes for a `--namespace-isolated` subvolume | `mds "allow rw path=<subvolume path>"`, `mon "allow r"`, `osd "allow rw pool=<data pool> namespace=<pool_namespace>"`, nothing else | the same |
| What `authorize` prints | nothing; the key is read back with `auth get` | nothing |
| A second `authorize` of the same entity | exit 0, the same key | the same |
| The isolated namespace's name | `fsvolumens_<name>` | **`fsvolumens__<group>_<name>`** |
| `fs subvolume create` of a subvolume that exists | exit 0, and the size and mode it was given are applied | the same |
| Guest root `chown`ing its home's root with an `allow rw` key, and a later `create` | allowed; a later `create` kept the uid and gid (1000) and mode 0700 | not asked |
| `fs subvolumegroup create` of a group that exists | exit 0 | exit 0 |
| A second `deauthorize` | exit 2, `ENOENT: auth ID ... doesn't exist` | the same |
| `auth get` of an entity that does not exist | exit 2, `ENOENT: failed to find ... in keyring` | the same |
| `evict` with no sessions | exit 0 | exit 0 |

The namespace's name differs between the two releases, and the difference is an isolation boundary. On 19.2.3 it does not carry the group: the provisioning identity of group `billet-dep1` created a subvolume named `other` in its own group, whose namespace was `fsvolumens_other`, the same as group `billet-dep2`'s home `other`; it authorized a key for it and read the other home's object with that key. On 20.2.0 the same steps gave the attacker `fsvolumens__billet-dep1_other` and the read was refused. So billet holds a home's namespace to exactly `fsvolumens__<group>_<name>`, refuses one that is not (which every home on 19.x is), and `billet check` refuses a manager older than 20. A group may hold neither `_` (group `a` with home `b_x` and group `a_b` with home `x` would share a namespace) nor `-` (below).

### The provisioning identity

An identity created with `mon 'allow r, allow command "auth get" with entity prefix client.billet-home-<group>-'` and `mgr` caps naming only `fs subvolume create`, `info`, `authorize`, `deauthorize`, `evict` and `fs subvolumegroup getpath`, each `with vol_name=<fs> group_name=<group>` (the first form of `ProvisioningCaps`; what it writes now is below), on both releases:
- provisioned, authorized and read back a home in its own group;
- was refused (`EACCES`) a subvolume in another group or in no group, `auth get-or-create` of any entity, `auth ls`, `auth get`, `auth export` and `auth print-key` of `client.admin`, `auth get` of its own entity, `fs subvolume rm`, `fs volume rm` and `config set`;
- was refused (`EPERM: auth ID ... exists and not created by mgr plugin`) when it asked `authorize` to add a subvolume's caps to `client.admin` or to itself;
- could read `fs ls`, `mon dump` and `osd pool get-quota`, which its `mon 'allow r'` covers.

**But that identity could still be given `client.admin`'s key** (measured on 20.2.0): `fs subvolume authorize <fs> <its subvolume> admin --group_name <its group> --tenant_id t --allow-existing-id` answered with admin's key and added the subvolume's path and namespace caps to admin's. With `authorize` confined by `auth_id prefix billet-home-<fs>-<group>-`, the same call, and an authorize of any id outside the prefix, answered EACCES, and one inside it reached the command. **Nor can its caps require `--namespace-isolated`**: a cap naming `namespace_isolated=true` refused even an isolated create, so such an identity can create an unisolated subvolume and be given a pool-wide OSD cap, which is every object in its volume's data pool. So homes need a volume of each deployment's own, which `billet check` and every `Ensure` prove by listing it: `fs subvolumegroup ls` and `fs subvolume ls`, granted `with vol_name=<fs>` and answered EACCES for another volume (measured). The key prefix names the volume as well as the group, `client.billet-home-<fs>-<group>-`, so two deployments whose groups share a name in their own volumes still have prefixes neither starts. The `auth get` prefix includes the group, so one deployment's provisioning identity cannot read another's keys on a shared cluster, and as long as no group's prefix starts another's: `client.billet-home-billet-` is a string prefix of every key in a group `billet-prod`, so a group may not hold `-`. With these caps the identity was also refused `fs subvolume ls` of its own group and `fs volume ls` (EACCES), which `billet check` asks so that an identity with `mgr "allow *"` fails it; `mgr module ls` is answered, being a monitor command its `mon "allow r"` covers.

### The host role

`ceph-homes.yml`, converged twice into the 20.2.0 cluster over a docker connection: the first pass created the volume, waited for its MDS, set a 4 GiB quota on its data pool, created the group and the identity with the caps above, and installed a 0600 keyring; the second changed nothing. An earlier pass met an identity of that name left with other caps by the probes, and `get-or-create` refused it (`EINVAL: key ... exists but cap mgr does not match`). That pass also showed `ceph ... -o <keyring>` truncating the file before the command failed, which left a 0-byte keyring, mode 0644, where a working one could have been. The role makes the identity with `get-or-create` and installs the keyring read from `auth get` at 0600; it does not reset an existing identity's caps (see round seven). The rbd identity's task in `ceph.yml` still writes with `-o`.

`fs subvolume evict` filters by the client's reported root (read from Ceph's source, not measured): a client that mounted a directory inside the subvolume is not evicted by it, so a revoked key's session can outlive the revocation until its guest is gone or its tickets lapse.

## Isolation, as guest root holding one owner's key

With owner A's key and nothing else, on both releases:

| Asked | Answer |
|---|---|
| write and read an object in A's own namespace | allowed |
| list B's namespace, write into it | `Operation not permitted` |
| list the data pool's default namespace, or every namespace | `Operation not permitted` |
| list the metadata pool | `Operation not permitted` |
| `auth ls`, `auth get client.admin`, `auth get` of B's key, `auth get-key client.admin` | `access denied` |
| `config-key ls`, `config-key get` of a key an administrator set, `config-key dump` | `access denied` |
| `config dump`, `config generate-minimal-conf`, `mgr services`, `osd dump`, `fs dump`, `mon dump`, `log last` | answered: the cluster's maps, its central configuration (which Ceph keeps secrets out of, in `config-key`), its services' addresses and its recent log, what any CephFS client's `mon "allow r"` reads |
| `fs subvolume ls` | `access denied` |
| mount A's subvolume path, write a file | allowed |
| mount B's subvolume path, the group's directory, or `/` | `mds.0 rejected us (non-allowable root ...)` |
| set `ceph.quota.max_bytes` on A's own home | `Permission denied` |
| `chown` A's own home's root as root | allowed (what `billet guest home mount --owner` does) |
| make a snapshot (`.snap/x`) in A's own home | `Permission denied` |

`TestAnOwnersHomeIsClosedToAnotherOwner` (`internal/store/ceph/realhomes_test.go`) asks all of these through `Homes.Ensure`, each negative case held to the refusal measured for it. It passed against both clusters, with a provisioning identity created by hand from those caps, and against the 20.2.0 cluster with the one the host role's `ceph-homes.yml` created; since `Ensure` now refuses a namespace without its group, it runs only against 20.x, and on 19.2.3 it stops at that refusal.

## What does not bound a home

| Question | Measured |
|---|---|
| Is a subvolume's quota a bound on the bytes its key can store? | **No.** With A's key, `rados put` wrote four 64 MiB objects into A's namespace (256 MiB) under a 100 MiB quota, on both releases. A CephFS quota is enforced by the client, and here the client is guest root. Through the filesystem, `dd` stopped at the quota with `Disk quota exceeded`. |
| Does a pool quota bound it? | **Eventually.** On 19.2.3, with the data pool's quota at 512 MiB, twelve consecutive 64 MiB writes all succeeded, the pool held 1.1 GiB, and only then did the monitor flag it `full,full_quota` and report `POOL_FULL`. The quota is enforced on the statistics the OSDs report, so it lags by the writes made between two reports. |

So a home's storage is bounded by the homes data pool's quota, all homes together and approximately, never by the subvolume quota. One owner can fill the homes pool and so deny every other owner a write to theirs. The image and cache pools are another pool's quota and are not touched. A per-owner bound is not something cephx can give; it belongs to storage admission (#516).

## The guest's network

| Question | Measured |
|---|---|
| Does a mark set in the `bridge` family's prerouting chain reach the `inet` filter hooks? | yes: `TestRealEgressReachesTheStorageNetworkOnlyByTheMark` (`internal/egress/realstorage_linux_test.go`), on kernel 7.0, reached a listener on the host's own address (the `input` hook) and one behind the host (`forward`) only through the mark, and was dropped at a port just past Ceph's range and when the guest's rules carried no storage network |
| nft accepts the role's guard with the storage set and rule | yes, `nft -c` on both renderings (`tests/guest-storage-check.yml`) |
| A guest's marked storage traffic with the guard's unmarked-drop rule ahead of its established flows | still reached the storage listeners, and the unmarked control was still dropped (`realstorage_linux_test.go`); a forged packet on an established flow was not staged |
| An unmount through `/proc/self/fd/<pinned parent>/<name>` | removed the mount at that name and no other, after the target's ancestor was renamed and a plain directory put at its path (tmpfs, kernel 7.0, `TestAPinnedUnmountRemovesTheMountItNamesAndNothingElse`) |

## Firecracker's metadata

| Question | Measured (v1.16.1) |
|---|---|
| Does `PATCH /mmds` replace the document or merge into it? | It merges: after a `PUT` of `command`, `jit-config`, `home` and `model-credential`, a `PATCH` naming only `model-credential` left the other three as they were. This is what `UpdateModelCredential` relies on. |

## The guest kernel

`make olddefconfig` on Linux 6.1.155 with `CEPH_LIB` and `CEPH_FS` enabled selects `NETFS_SUPPORT`, `CRYPTO_GCM`, `CRYPTO_GHASH` and `CRYPTO_GF128MUL`, and nothing else changes, for both `guest-kernel.config` and `guest-kernel-aarch64.config`. 6.1 has the mount syntax `<entity>@<fsid>.<fs>=<path>` with `mon_addr=` (5.17 and later) and msgr2's secure mode (5.11 and later).

## A Bedrock user's role

billet assumes the role an owner names with an external id it derives, `billet-<deployment>-<org id>-<user id>`, and a session named `billet-<org id>-<user id>`, for at most an hour (STS's ceiling when the caller is itself an assumed role). The role trusts the control plane's AWS principal and requires that external id, so an owner who names someone else's role is refused by that role:

```json
{
  "Effect": "Allow",
  "Principal": {"AWS": "arn:aws:iam::<control plane's account>:role/<control plane's role>"},
  "Action": "sts:AssumeRole",
  "Condition": {"StringEquals": {"sts:ExternalId": "billet-<deployment>-<org id>-<user id>"}}
}
```

Its permissions are the owner's to choose (`bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` on the models the agent uses). No live STS call was made for this record: `AssumeRole`'s request and response are tested against a stand-in.

## Not measured here

- A Firecracker guest mounting its home with the kernel client: since measured, on 2026-12-02, through `billet guest home mount` in two guests at once (One agent home from two guests, below), though not yet through a workspace's own launch path.
- The orchestrator's MDS deployment for `ceph fs volume create` under cephadm. These clusters had no orchestrator, and the host role waits for an active MDS rather than assuming one.
- Two workspaces of one owner sharing a home while one is suspended and resumed (ADR-017's shared-home item), which needs suspension (#514).

## Round four (2026-11-30, 20.2.0 and kernel 7.0)

- **A pool's application metadata marks a homes volume.** `ceph osd pool application set cephfs.realhomes.data cephfs billet_homes billetdep1` by `client.admin` answered 0, and `osd pool application get` lists it beside the volume's own `data` key; the same set by the provisioning identity answered `EACCES` (exit 13). The host role sets it on a volume it creates; converged against `rolehomes`, a volume an earlier converge made without it, the role refused at "Require a volume made for these homes" naming both pools, and against a new volume `rolehomes2` it created the volume, marked both pools, created `client.billet-homes-rolehomes2-rolegroup` with exactly `ProvisioningCaps`, and changed nothing on a second pass. `TestAnOwnersHomeIsClosedToAnotherOwner` passed with that identity, `Check` requiring the mark.
- **An identity of another volume is not taken over.** Naming `client.billet-homes`, whose caps name `rolehomes`, for `rolehomes2` refused at "Require an existing provisioning identity to be this volume's and group's", and its caps were unchanged; naming `admin` refused at the first assertion, before any Ceph command.
- **nft lists the two matches the guard check reads** (nftables 1.0.9): `ct state established,related` as `{"op": "in", "left": {"ct": {"key": "state"}}, "right": ["established", "related"]}`, and `ip daddr != { 10.1.0.0/24 }` with one element as the bare prefix, not a set. `TestRealEgressReachesTheStorageNetworkOnlyByTheMark` passed with the check reading the exclusion and the unmarked drop's order from the real listing.
- **A bind of a mount is another mount of the same device.** On tmpfs as root, a pinned unmount of a target whose mount had been bound elsewhere removed the target and left the bind, which `mountinfo` lists with the same `major:minor`; the unmount now answers that the filesystem's other mounts remain.

## Round five (2026-11-30, 20.2.0 and kernel 7.0)

- **An identity's ownership is its existing authority over these homes.** The role sets an existing identity's caps only when they already carry `entity prefix client.billet-home-<fs>-<group>-` and `auth_id prefix billet-home-<fs>-<group>-`, each ended by its cap. An operator's identity with only `fs subvolumegroup getpath` on `rolehomes2`/`rolegroup` was refused and its caps were unchanged; the role's own identity converged again with nothing changed.
- **nft lists the whole unmarked drop** as the matches `iifname == "@guest_ifaces"`, `mark != 2984771584`, `daddr == "@storage_v4"`, `daddr != {set}`, `tcp dport == {"set": [3300, 6789, {"range": [6800, 7568]}]}`, then `counter` and `drop` (nftables 1.0.9). The guard check accepts that and nothing narrower, and `TestRealEgressReachesTheStorageNetworkOnlyByTheMark` passed with its guard using `@guest_ifaces` as the role's does.
- **A copy of a mount in another mount namespace shares its device.** As root, a child started with `unshare -m --propagation private` while a tmpfs was mounted kept its copy after this namespace's was unmounted, and `/proc/<child>/mountinfo` listed it with the same `major:minor`; the pinned unmount now reads every namespace and says so.

## Round six (2026-11-30, 20.2.0 and kernel 7.0)

- **Ownership is the two key-reading grants, word for word.** A cleanup identity with `allow r, allow command "auth rm" with entity prefix client.billet-home-rolehomes2-rolegroup-` and `allow command "fs subvolume deauthorize" with vol_name=rolehomes2 group_name=rolegroup auth_id prefix billet-home-rolehomes2-rolegroup-` (Ceph accepted those caps) carries both prefixes and reads no key; the role refused it and left its caps as they were, and converged its own identity again with nothing changed.
- **A namespace scan of a real host reads cleanly.** As root on the test host, which runs Docker containers, `Unmount` of a plain directory read every thread's namespace and answered unmounted: a container's root reads as `/` after its pivot_root, and no namespace there was held by a handle alone.

## Round seven (2026-11-30, 20.2.0 and kernel 7.0)

- **The role never resets an existing identity's caps.** Rounds four to six each found an existing identity a reset would have handed these homes' keys. `get-or-create` with exactly `ProvisioningCaps` answered `EINVAL: key for client.<name> exists but cap mgr does not match` for an identity of another volume, an operator's `getpath`-only one and a cleanup identity holding the two prefixes on `auth rm` and `deauthorize`, each left unchanged; the role's own identity converged again with nothing changed, and a fresh volume `rolehomes3` was created, marked before its MDS wait, given its identity, and unchanged by a second pass.
- **The guard check accepts the role's own guard.** `network.nft.j2` rendered with a homes block, two guest networks, the SMTP refusal and all three rate limits, and loaded into a throwaway namespace, passed `checkStorageGuard`; with its unmarked drop deleted by handle, it was refused (`TestRealTheRolesRenderedGuardIsProved`).
- **A thread that exited and is not yet reaped** answers `ENOENT` for its `ns/mnt` and `root` and `EINVAL` for its `mountinfo` (Linux 7.0); the namespace scan reads that `EINVAL` as ended.

## Round eight (2026-11-30, 20.2.0)

- **A create interrupted before its marks is finished by the next converge.** The role records a create under `config-key billet/homes/creating/<fs>` (only an administrator can write it; the provisioning identity was refused `EACCES`), creates the volume, marks every pool while the record stands, and removes the record once each pool carries the mark. With the record set and `rolehomes5` created by hand and left unmarked, the next converge marked both pools and removed the record; a fresh `rolehomes4` left no record after its first pass and changed nothing on its second; the unrelated unmarked `rolehomes` was still refused. `config-key get` prints the value on stdout and answers rc 2 for an absent key; `rm` of an absent key answers 0.

## Round nine: homes in real workspaces (2026-12-02, Ceph 20.2.3, guest kernel 6.1.155)

`TestRealFirecrackerWorkspacesMountTheirOwnersHomesAndNoOneElses` (internal/e2e) on ubuntu-01, against a throwaway single-node Ceph 20.2.3 cluster bound to a private bridge, the host's client at 20.2.0, the homes volume made and marked as the host role makes one and its provisioning identity holding exactly `ProvisioningCaps`. The golden was a clone of the published x86_64 generation with this branch's billet, guest agent, units and both agents installed by their pinned installers, booted on guest-20261202-061630's kernel (`CONFIG_CEPH_FS=y`, `CONFIG_CRYPTO_GCM=y`). Three workspaces of two owners, started through the control plane over the node wire; the host's guard was given the storage set and the unmarked drops rendered from the host role's own template for the run alone.

- **Each guest mounts its own owner's home with its own kernel client:** `stat -f -c %T /var/lib/billet/home` answers `ceph` in all three; a file written in one owner's first workspace is read in their second, and the other owner's workspace does not see it.
- **One subvolume, several auth ids:** the owner's two workspaces mounted the same subvolume each with its own compute's key (`billet-home-<fs>-<group>-h<owner>-<compute>`), both read back with exactly confined caps.
- **Guest root in A, holding A's key, is refused B's home:** `mount -t ceph` of B's path with A's entity and key answers `mount error 13 = Permission denied`, where the same command on A's own path mounts (the guest's `mount.ceph` helper prints `modprobe: FATAL: Module ceph not found` beside both, since the kernel has CephFS built in and ships no modules, and goes on). Through RADOS, A's key was refused B's namespace, the default namespace, every namespace and the metadata pool.
- **Destroying A revokes A's compute's key and nothing else:** after the destroy `auth get client.<A's entity>` answers ENOENT, and A2's mount of the same home still writes and syncs.
- **The coding agent starts from its own unit and outlives the guest's agent:** `billet-guest-coding-agent.service` active, `billet-agent.service` inactive, the tmux server in the coding agent's unit's cgroup, its pane running `/usr/local/bin/claude --remote-control <workspace>` with `CLAUDE_CONFIG_DIR` in the home and `CODEX_HOME=/home/runner/.codex`, whose `auth.json` and `config.toml` link into the home's `codex/`. The guest kernel has no `ns_last_pid`, so the start scattered the agent's pid by forking a drawn count of throwaway processes (2935 in one run).
- **Claude Code needs its vendor's hosts in the workspace's egress list:** with only `example.com` allowed, Claude Code 2.1.331 printed `Unable to connect to Anthropic services` / `Failed to connect to api.anthropic.com: EAI_AGAIN` and exited, and the start said its session ended as it started; with `api.anthropic.com`, `claude.ai`, `claude.com` and `platform.claude.com` allowed it stayed up at its first-run sign-in screen. Without a login it waits there rather than exiting.

Run again on the final tree (2026-12-02, 12:11–12:14 UTC), after #1229's control plane, #1238's clone and the hold of a home given elsewhere had merged into the branch. The golden was rebuilt as barrier revision 4 from the same published generation. The test passed in 115 s, its keys now read without changing anything: each compute's key was there before its destroy and gone after, and every other compute's key was still there each time. Its cleanup removed both owners' subvolumes once every VMM of theirs was proved gone.

Not measured in this round: the owner's claude.ai sign-in through `/login` in a held workspace, and the Remote Control session then listed under the workspace's name in claude.ai/code and the Claude app. The workspace was held for 24 minutes with its agent at sign-in and nobody attached. The next round measured it.

## Round ten: the owner's sign-in, and a resume in a second workspace (2026-12-03, Ceph 20.2.3, guest kernel 6.1.155)

`TestRealFirecrackerAConversationIsResumedInANewWorkspace` (internal/e2e) on ubuntu-01, in a realsandbox of its own (#1310, with #1314's terminal), against the same throwaway Ceph cluster. The sandbox loaded the host role's guard rendered for its bridge with the cluster's storage network. The golden was a clone of the published x86_64 generation with main's billet, guest agent and units, Claude Code 2.1.331 and Codex installed by their pinned installers, and the root filesystem checked by `e2fsck -f` before its snapshot.

- **The owner signs in, and the Remote Control session is listed (#1151):** the owner attached to workspace `resume-a`'s held agent, finished `/login` in the browser, and saw `resume-a` in their claude.ai/code list as a Remote Control session. The agent's screen said `/remote-control is active · Continue here, on your phone, or at https://claude.ai/code/session_…`. The agent answered the owner's turn at 02:03 UTC.
- **The conversation is kept in the owner's home:** A's guest found the conversation's one transcript at `claude/projects/-work-acme-test/<conversation>.jsonl` in the home, 367407 bytes, holding the owner's turn.
- **A second workspace resumes it, from the same home, with the agent told to (#1037):** B, created resuming the conversation, ran `claude --remote-control resume-b --resume <conversation>` and found the transcript in the shared home.
- **But what A's guest had not flushed was lost when A's VMM was stopped (#1316):** B found the transcript at 1397 bytes, and B's agent was gone moments later. Claude Code's writes sat in A's CephFS kernel client's page cache, and the VMM is stopped with SIGKILL. A resume's proof waits on #1316's flush before every stop.
- **A guest needs DHCP and the host's services through a sandbox's guard (#1313):** a guard rendered with only port 53 admitted for guests dropped their DHCP to the sandbox's dnsmasq. The golden build's guest never got an address and never reached its hold, and capture failed with `nothing in the guest is listening on that port`. Rendered with the role's defaults (udp 53 and 67, tcp 53 and 7718), it held.

## Round ten: the control plane provisions and revokes (2026-12-02, Ceph 20.2.3, guest kernel 6.1.155)

#1157, #1214 and #1215 moved the provisioning identity off every workspace node: the control plane authorizes each compute's key, records it owed in the ledger before it does, hands it to the node with the start, and revokes it once the compute is proved gone. Measured on ubuntu-01, the reference Firecracker host, against a throwaway Ceph 20.2.3 cluster in containers on a private bridge (10.253.8.0/24), under a volume, group and MDS of the run's own:

- **`TestRealFirecrackerWorkspacesMountTheirOwnersHomesAndNoOneElses` passed in 151 s**, with the server's `server.workspaces.homes.cephfs` holding the identity and each node's `node.ceph.homes` its public network alone. Three workspaces of two owners each mounted its own owner's home with the key the control plane gave its compute; guest root in A, holding A's key, was refused B's home (`mount error 13 = Permission denied`, after the mount helper's own `modprobe` complaint, since the guest's kernel builds the client in).
- **Every key was revoked by the control plane on its compute's proof**: after each destroy proved its VMM gone, the controller's next pass revoked that compute's key and recorded it revoked (`revoked the home key of a compute proved gone`, three times, 18:04:27 to 18:05:00 UTC), `auth get` answered ENOENT for each, and the owner's other workspace's key and mount were untouched until its own destroy. Afterwards no `client.billet-home-<volume>-<group>-*` entity was left.
- **The ceph client does not hold a cluster to `--fsid`** (client 20.2.0 against the 20.2.3 cluster): `ceph --fsid <another cluster's> fsid` answered the cluster's own fsid, exit 0, and an `auth get` under it answered that cluster's ENOENT. So the control plane reads its homes' `ceph.conf` once, at its start, and names a private copy in every command, so a conf repointed while it runs cannot move the cluster between a key's authorization and its revocation.
- **The ceph client runs under the server unit's sandbox**: as the `billet` service account, with the unit's `ProtectSystem=strict`, `PrivateTmp`, `MemoryDenyWriteExecute`, `SystemCallFilter=@system-service`, an empty `CapabilityBoundingSet` and the rest (`systemd-run` with those properties, systemd 259), the provisioning identity's `mon dump`, `fs subvolumegroup getpath`, and an `fs subvolume info` and an `auth get` of what is absent each answered as outside the sandbox (ENOENT for the last two).
- **The guard** was given the storage set and its two drops for the run alone: a production job's guest was refused the storage network on both monitor ports, the host, the LAN and the router, and reached the internet. Afterwards `inet billet_workspace` and `ip billet_workspace_nat` were put back from the snapshot and diffed equal, `billet_guard` diffed equal, and the whole ruleset differed only in production's per-job egress tables, which its jobs changed meanwhile.

## The agents' layout (2026-12-02, Claude Code 2.1.334, Codex 0.173.0)

Cold starts were measured with each agent's configuration on a CephFS home, unshaped and at an 80 ms round trip with 1% loss, about the path from ubuntu-01 to AWS. Unshaped the home cost nothing (Claude Code 2.2 s, `codex exec` 4 s). At 80 ms Claude Code took 9 s and `codex exec` 101 s: Codex keeps seven SQLite WAL databases in `CODEX_HOME` and takes an `fcntl` lock per transaction, a round trip to the MDS each. Claude Code's cost is its start alone, once per workspace since the agent then lives in tmux; turns 2 to 10 cost 40 to 80 ms beyond the API. Splitting Claude Code's directory by links broke three ways: a linked `settings.json` is refused, a refresh renames over a linked `.credentials.json` and strands the other workspaces' links, and its locks become each VM's. Codex resolves a linked `auth.json` and writes beside the target (`storage_file.rs`, `resolve_auth_file`, rust-v0.173.0, read), so a refresh keeps the link.

Ruled: `CLAUDE_CONFIG_DIR` is the home's `claude/`, whole, and no billet-set switch changes Claude Code's behaviour (`syncClaudeAiSkills` and `CLAUDE_CODE_PLUGIN_CACHE_DIR` barely moved the wall time, and the first is the owner's own setting). `CODEX_HOME` is the workspace's own `~/.codex`, on the VM's disk, whose `auth.json` and `config.toml` are links into the home's `codex/`, made by the agent's start as the runner account (`TestThePreludeLaysOutCodexsHomeAsRuled`). Codex's sessions, SQLite state and `auth.lock` are each VM's, so resuming a Codex session in another workspace is given up, and a refresh two workspaces make at once relies on Codex's compare-and-save and its reload on a 401, read from its source and not measured.

## One agent home from two guests (2026-12-02)

#1155: whether one owner's home, the coding agents' whole configuration directory (`CLAUDE_CONFIG_DIR=<home>/claude`, `CODEX_HOME=<home>/codex`), stands two VMs using it at once across a WAN. Measured on ubuntu-01, the reference Firecracker host (Firecracker v1.16.1), with:
- **The agents:** Claude Code 2.1.334, fetched by its native installer at 2026-12-02T04:53Z, and Codex CLI 0.173.0, its release asset checked against the release's sha256 at 2026-12-02T05:02Z. Both were signed in by the owner, with their own subscriptions, in a terminal lent to them; nothing here read a token.
- **The cluster:** a throwaway Ceph 20.2.3 cluster, a monitor, a manager, one BlueStore OSD on a 20 GiB file and an MDS, each in a container on host networking bound to a private bridge's address alone. The homes volume was made as the host role makes one: marked, quota'd, its group, and a provisioning identity with exactly `ProvisioningCaps`.
- **The guests:** two Firecracker guests (4 vCPU, 4 GiB) on that bridge, booting a 6.1.155 guest kernel built from main's `guest-kernel.config` (`CEPH_FS`, `CEPH_LIB`, `CRYPTO_GCM`, and `NFS_V4_1` for the EFS half), from a session image: a clone of a verified generation with the branch's billet and agent installed, by #513's recipe.
- **The home:** provisioned by `Homes.Ensure` and mounted in each guest by `billet guest home mount`, each guest with its own kernel client (`ms_mode=secure,noshare`).
- **The round trip:** netem on the host's side of each guest's tap (and an ifb for the guest's direction), only for packets to or from the cluster's address: half the round trip and 1% loss each way. The agents' own API traffic kept the host's path.
- **The reference route:** a TCP connect from ubuntu-01 into the reference deployment's AWS VPC over its Cloudflare WARP route measured 91 ms (2026-12-02), so the 80 ms rows are the real case.

The harness is `TestRealAgentHomeFromTwoGuests`, `TestAgentHomeProbe` and `TestAgentHomeLoginClient` (`internal/integration`), each skipped unless its environment names a run. What each step ran in the guests (the forced refreshes, the cold starts, the cleanup and the second mount) was a request to the harness written for the run, described under each heading below and not committed. The harness now makes the second mount itself (`BILLET_AGENTHOME_SECOND_MOUNT`). That's a reconstruction of what ran, not what ran: it mounts before the home's document stops being served (the run's harness never stopped serving it), and it passes billet's own `nosuid,nodev`, which the run's mount did not. The cluster, the bridge (its own DHCP and DNS, and an nft table that lets its guests reach only the internet and the cluster) and the session image were also made by hand for the run, and removed by name after it (Teardown, below).

### The guest kernel mounts the home

Both guests mounted the same subvolume through `billet guest home mount`, which read the home's document from a metadata URL, and `findmnt` showed `ceph rw,...,name=billet-home-<fs>-<group>-<home>,secret=<hidden>,ms_mode=secure,noshare,mon_addr=<monitor>:3300`. The guest's `/proc/filesystems` listed `ceph`. The owner signed in from guest A; guest B saw both logins at once.

### Each agent's lock for a login refresh (strace)

**Claude Code 2.1.334, one forced refresh** (`expiresAt` moved into the past, nothing else touched), in order:
1. `mkdir <dir>/.oauth_refresh.lock`, and `utimensat` of its mtime;
2. `mkdir <dir>.lock`, a lock beside the configuration directory itself, in the home's root, stamped the same way;
3. `<dir>/.oauth_refresh.lock.owner` written to a temporary file and renamed;
4. under `mkdir <dir>/.storage-write.lock`, the new `.credentials.json` written to `.credentials.json.tmp.<x>` and renamed over the old;
5. everything released in reverse order (`unlink`, `rmdir`).

The locks are directories made with `mkdir`, judged stale by their mtime against the checker's own clock, the semantics of proper-lockfile, which the binary bundles (`stale`, `update`, `retries`, `onCompromised`, `ELOCKED`). The credentials store's write lock is `stale: 15000` with 10 retries at 100–1000 ms; the refresh lock's `staleMs` is a value the strings do not show. The refresh held its locks for 0.5 s, so no renewal was observed. The stand-in below uses proper-lockfile's defaults (stale 10 s, renewal every 5 s). No `flock` or `fcntl` lock is taken on the credentials.

**Codex CLI 0.173.0, from its source at `rust-v0.173.0` (read 2026-12-02), not measured:**
- **No forced refresh:** moving `last_refresh` into the past caused none. A proactive refresh keys on the access token's JWT expiry (`proactive_refresh_reason`, `codex-rs/login/src/auth/manager.rs`), and `last_refresh` counts only for a token without one.
- **The refresh POST takes no cross-process lock:** the `refresh_lock` semaphore is per process.
- **Persisting the new tokens takes `flock` (Rust's `File::lock`) on `CODEX_HOME/auth.lock`** (`lock_for_write`, `storage.rs`). Under it, Codex re-reads `auth.json`, refuses to write if the tokens changed meanwhile ("Account credentials changed during refresh"), and writes by a temporary file, `sync_all` and a rename. On a 401 it reloads `auth.json` from disk.
- **So two VMs refreshing at once** can both post the same refresh token, and rely on the compare-and-save and the reload-on-401 to converge. A reused token is classified `refresh_token_reused`.
- **What the strace did show:** `flock` on `thread-writer-locks/*.lock` and `installation_id`, and SQLite's `fcntl` byte-range locks.

### The lock under contention (stand-in)

`TestAgentHomeProbe`'s `refresh` mode in both guests at once, on a stand-in credentials file in a directory of its own. Each trial:
1. takes the lock as proper-lockfile does;
2. reads the file, and adopts a refresh another holder made for the trial;
3. otherwise posts the file's token and writes what comes back.

The posts go to a stand-in endpoint the orchestrator serves, which rotates the refresh token on every use, so a token posted twice is refused. Settings:
- stale 10 s, renewal every 5 s, 40 retries at 100–1000 ms, rename writes;
- 100 trials per row.

| Path to the cluster | Refreshes | Adopted | Posts refused | Stale locks taken | Trial p50 / p95 / max |
|---|---|---|---|---|---|
| unshaped | 100 | 100 | 0 | 0 | 34–144 ms / 159 ms / 193 ms |
| 20 ms, 1% loss | 100 | 100 | 0 | 0 | 0.5 s / 1.1 s / 1.9 s |
| 80 ms, 1% loss | 100 | 100 | 0 | 0 | 0.6–1.3 s / 4.0–9.4 s / 15.1 s |
| 200 ms, 1% loss | 100 | 100 | 0 | 0 | 1.8–3.6 s / 11–18 s / 36.7 s |
| 80 ms, A stalls 15 s between its read and its post, renewals stopped | 100 | 98 | **2** | 2 | 0.6–1.2 s / 4.0–8.4 s / 16.6 s |
| 80 ms, B's lock clock 20 s ahead (the probe's `BILLET_AGENTHOME_SKEW_MS`, not the guest's clock) | 100 | 100 | 0 | **45** | 1.0–1.4 s / 3.1–6.6 s / 9.7 s |

Where the guests are given as a range, the two differed: the one that usually waited for the other's lock is the higher figure.

**What the method can and cannot show:**
- **When trials ran:** both guests started each trial at the same scheduled instant, 2 s apart, or back to back once a trial ran longer than that. Whether a given trial's two attempts overlapped was not recorded. What shows they contended is the waiting guest's longer trials (unshaped: p50 144 ms against 34 ms) and the split of which guest refreshed. Two guests drifted a trial apart would have produced the same counts without contending. The probe now records each trial's attempts and time waited, and holds every trial at a barrier until both guests reach it.
- **The stand-in endpoint was shaped too:** it shared the cluster's address, so each refresh post took one more shaped round trip while its lock was held. That's a longer hold than the agent's, whose post goes to its own endpoint. The harness now refuses that layout.
- **No compromise was observed, because the probe read too early:** it read whether a holder's lock had been taken before a renewal could notice, so a holder never reported it. The column is left out. The release now judges the lock, and a stolen lock is reported.
- **The stand-in differed from proper-lockfile 4.1.2 in three ways, since corrected.** They changed its file operations, and so its timings, slightly; on the skewed guest's own locks they also changed the time stamped:
  - a new lock's stamp was not rounded up to the next second plus 5 ms, as proper-lockfile's precision probe rounds it. The stand-in now rounds every new lock so. proper-lockfile caches its probe for the process, so it rounds only the process's first lock, and its later ones keep mkdir's own time. The stand-in's stamps (up to about a second ahead) and its count of calls therefore still differ from it;
  - a renewal read its stamp back instead of remembering it;
  - a failed renewal waited for the next period instead of 1 s.

**Findings:**
- **Every trial had exactly one refresh at every round-trip time, and no post was refused,** in whatever contention occurred: #1155's criterion was met for latency and loss, as far as the method above can say.
- **The lock fails as a timer lock does.** A holder stalled past the stale window loses its lock to the other VM, and both trials in which the stalled guest held the lock ended with its late post refused.
  - At the time of the run the endpoint refused any token but its current one; its verdicts did not tell a reuse apart. The refused post was nonetheless a spent token, by the run's construction: it carried the token the stalled guest had read before its stall, which the other guest then read and posted.
  - The other guest took the stale lock because its 40 retries outlasted the stale window. The credentials store's own 10 retries at 100–1000 ms sleep about 7.5 s in all. With each attempt's own round trips on the shaped path added, whether that would give up before the 10 s stale window, or take the lock just as it went stale, was not measured.
  - Whether the real endpoint, seeing a reuse, also revokes the newer token the other VM holds was not measured; the stand-in does not.
- **A clock more than the stale window ahead takes a live lock** (45 of 100). It led to no refused post here, because the holder had already refreshed, or re-read the file under its lock, before the thief posted. A slower holder would not have.

**A design constraint follows from the stalled holder.** A VM paused or suspended in the middle of a login refresh, then resumed, posts a refresh token that another VM has meanwhile spent: its lock goes stale while it is paused, so another VM refreshes in the meantime. Its refused post is a failed refresh, which may end its login; how the agent answers that refusal was not measured. And if the endpoint answers a reuse by revoking the whole login, every VM is logged out, which was not measured either; the stand-in shows only the refused post. This bears on three things, which should name this record:
- **Suspend and resume (#514):** a workspace suspended with its agent mid-refresh and resumed later.
- **Any other pause that is later resumed**, for whatever reason it was taken.
- **#1039's guarded removal,** which pauses a workspace's VMM before it removes it. It is safe from this only because a VM paused there is destroyed and never resumed. The resume its recovery can make after a failed removal (#1205) is a resumed pause, and meets this constraint.

### Real refreshes from both guests at once

Claude Code itself, signed in to the owner's own account: 2 trials per setting, each starting both guests, so 4 forced-start invocations per setting. How many refresh posts those made was not counted; the trace counted only writes of the credentials file:
1. guest A moved `expiresAt` into the past;
2. both guests started `claude -p` at the same instant, under strace counting their own renames of `.credentials.json` (each a write of the file, by a refresh or by an adopter rewriting it);
3. 25 s later, a plain run in each guest checked the login.

| Path to the cluster | Runs (2 guests × 2 trials) | Succeeded | Still signed in after | Credential writes | `claude -p` wall |
|---|---|---|---|---|---|
| unshaped | 4 | 4 | 4 | 2 | 2.2–4.5 s |
| 20 ms, 1% loss | 4 | 4 | 4 | 3 | 3.7–5.6 s |
| 80 ms, 1% loss | 4 | 4 | 4 | 3 | 9.7–16.6 s |
| 200 ms, 1% loss | 4 | 4 | 4 | 2 | 18.3–20.0 s |

No run was logged out. In two trials (one at 20 ms, one at 80 ms) both guests wrote the file once; the trace cannot tell a second refresh from an adopter's rewrite, and neither ended a login.

### Codex's primitive under contention

Both guests at once, 100 rounds each, in a Python script in the guests (the guest image's `python3`), doing what Codex does when it persists a refresh:
1. `flock(LOCK_EX)` on `auth.lock`;
2. read `auth.json`;
3. write the next document by a temporary file, `fsync` and a rename;
4. release.

| Path to the cluster | Final counter | Unparseable reads | Round p50 / p95 / max (waiting for the other guest included) |
|---|---|---|---|
| unshaped | 200 of 200 | 0 | 59 ms / 79–84 ms / 1.8 s |
| 80 ms, 1% loss | 200 of 200 | 0 | 2.2 s / 2.9 s / 3.6 s |

CephFS's `flock` excluded the two kernel clients from each other: no update was lost. That covers Codex's commit; its refresh POST is outside any cross-process lock (above).

### Cold start, and what it waits on

Guest A, page cache dropped before each run, `claude -p 'Reply with the single word ok.'` and `codex exec --skip-git-repo-check` with the same prompt. Each includes one model call. The home calls in this table were traced with `strace -f` on file calls alone (open, stat, mkdir, rename, unlink, `getdents64`, `fsync`, `fcntl`, `flock`). The per-path figures after it trace every call per thread (`strace -ff`), in other runs, so they count more.

| Path to the cluster | `claude -p` | `codex exec` | Claude's home calls (sum of their time) | Codex's home calls (sum) |
|---|---|---|---|---|
| local-disk copy of the home | 1.9–2.4 s | 3.7–4.3 s | 526 (13 ms) | 1112 (33 ms) |
| unshaped | 2.2–2.6 s (first run 5.0 s) | 3.9–4.2 s (first run 22.4 s) | 550 (39 ms) | 360 (34 ms) |
| 20 ms, 1% loss | 2.8 s | 27 s | 418 (0.47 s) | 2157 (6.9 s) |
| 80 ms, 1% loss | 7.7–9.1 s | 79–101 s | 445 (2.1 s) | 2737 (30 s) |
| 200 ms, 1% loss | 16 s | 211 s | 437 (5.2 s) | 2977 (107 s) |

Codex's home calls are not the same work in every row: each start refreshed what its caches held (plugins, models) as it found them, so the counts are as traced and differ between runs.

Unshaped, the home is not the cost: Claude's first connection to its API came 0.48 s after exec on CephFS and 0.43 s on local disk, DNS was answered by the guest's own resolver in under a millisecond, and the process spent its time waiting in `epoll` and `futex`. Each agent's first run after the guests started was slower once, and why was not found. Per-thread traces (`strace -ff`) at 80 ms show where the time goes, as syscall seconds summed across threads, which run in parallel and so add up to more than the wall time:
- **Codex:** its six SQLite databases in WAL mode (`state_5`, `thread_history_1`, `logs_2`, `goals_1`, `queue_1`, `memories_1`) lock with `fcntl` byte ranges on every transaction: 556 `fcntl` calls took 24 s summed in one start, about 43 ms each on average. A lock the MDS has to grant costs a round trip, and not every one does. The `-shm` and `-wal` files took most of the rest. After them come `plugins/` (4,827 calls on its curated remote plugins' cache), `cache/` and `models_cache.json`.
- **Claude:** `skills/` (393 calls, re-synced from claude.ai at every start), `plugins/`, `.claude.json` with its lock and temporary file, `sessions/` (a `<pid>.json` and a `<pid>.<hash>.key` per process), `cache/`, `projects/`, `state/` and `settings.json`, each one or a few round trips.

**A turn once running costs about one round trip.** One stream-json session at 80 ms, its 10 prompts sent one at a time: the first turn took 6.1 s (start-up), and each later turn 0.6–1.3 s, of which 40–80 ms was beyond the API's own time (the difference of the cumulative `duration_api_ms`). The home's work in a turn (0–157 calls) was the transcript's append and `projects/`, on background threads. A transcript line is a buffered `write` with no `fsync` (8 in a `-p` run, each well under a millisecond); only the session file's first open costs a round trip.

**What can be moved off the home:**

| Change, at 80 ms | Effect |
|---|---|
| Codex `sqlite_home` in `config.toml`, or `CODEX_SQLITE_HOME` (`codex-rs/config/src/config_toml.rs:387`, `codex-rs/state/src/lib.rs:149` at `rust-v0.173.0`) | all six databases move; `codex exec` 79–85 s → 37–43 s; `auth.json` and `config.toml` stay in `CODEX_HOME` |
| Codex with a local `CODEX_HOME`, `auth.json` and `config.toml` symlinked to the home | `codex exec` 4.0–4.7 s. Codex resolves a symlinked `auth.json` and writes beside its target (`resolve_auth_file`, `storage_file.rs`), so a refresh keeps the link. Its `auth.lock` becomes per VM, and its sessions and rollouts stay local, so a conversation does not resume on another VM |
| Claude `syncClaudeAiSkills: false` in the home's user settings (https://code.claude.com/docs/en/skills, read 2026-12-02) | `skills/` 405 calls (7.0 s summed; 393 in the per-path run above) → 93 (1.3 s); the synced skills move to `skills/.trash`; the `--settings` flag does not honour it |
| Claude `CLAUDE_CODE_PLUGIN_CACHE_DIR` on local disk (in 2.1.334's strings, not on the env-vars page) | `plugins/` 147 calls (5.2 s) → 74 (1.3 s) |
| both Claude changes together | start-up wall 7.7 s → 7.0–7.4 s: the work they remove runs off the critical path |
| Claude with a local `CLAUDE_CONFIG_DIR`, `.credentials.json`, `settings.json`, `CLAUDE.md` and `projects/` symlinked to the home | 3.5–5.7 s. **It breaks.** The symlinked `settings.json` did not load ("These settings did not load, so nothing in them is in effect"). A forced refresh renamed the new credentials over the link, leaving the shared `.credentials.json` expired and holding a refresh token the rotation had spent, which would log out every other VM; the file was moved back by hand. Every lock it takes is local (`<dir>/.oauth_refresh.lock`, `<dir>.lock`, `<dir>/.storage-write.lock`), so VMs no longer exclude each other |

### Two writers of one document

`TestAgentHomeProbe`'s `rewrite` mode: both guests read a JSON document, set their own key and write it back by a temporary file, `fsync` and a rename, as both agents write theirs, 100 rounds each.

| Path to the cluster | Torn or unparseable reads | Own writes found lost on a later read, unlocked (A / B) | The same, under the lock |
|---|---|---|---|
| unshaped | 0 | 0 / 1 | 0 |
| 20 ms, 1% loss | 0 | 18 / 21 | 0 |
| 80 ms, 1% loss | 0 | 30 / 17 | 0 |
| 200 ms, 1% loss | 0 | 27 / 22 | 0 |

A rename never exposed a partial document to the other client. Without a lock, read-modify-write loses updates, as it would on one host, more often the longer the round trip. Claude writes `.claude.json` under `mkdir .claude.json.lock` (strace above), which this stand-in's locked rows model.

### Transcript appends

`TestAgentHomeProbe`'s `append` mode, 300 appends of 2 KiB in each guest at once, each opened, written and closed as a transcript line is:

| Path to the cluster | Without `fsync`, p50 / p99 / max | With `fsync`, p50 / p95 / p99 / max |
|---|---|---|
| unshaped | 0.02–0.03 ms / 0.05–0.09 ms / 1.5 ms | 4.3 ms / 7.5 ms / 11 ms / 13 ms |
| 20 ms, 1% loss | 0.02 ms / 0.06 ms / 42 ms | 24 ms / 44 ms / 109–250 ms / 498 ms |
| 80 ms, 1% loss | 0.02 ms / 0.09 ms / 88 ms | 83 ms / 164 ms / 373–454 ms / 719 ms |
| 200 ms, 1% loss | 0.02 ms / 0.05 ms / 365 ms | 204 ms / 407 ms / 833–1012 ms / 6.4 s |

Each file was afterwards exactly as long as what was appended to it; the probe then checked only the length, and now reads every line back. Claude's transcript writes take no `fsync`, so they are the first column.

### One VM's cleanup and another's live session

Guest B held a live Claude session: a stream-json session whose input stayed open, after one turn. That gave it `sessions/<pid>.json`, `sessions/<pid>.<hash>.key` and its transcript under `projects/`. Guest A then ran, in order:
1. three `claude -p` starts;
2. a start with `cleanupPeriodDays: 1` in the home's settings, and B's transcript backdated three days;
3. a start with A's clock three days ahead.

None of them removed any of B's files, `.claude.json` parsed after each, and B's session then took another turn. Each process removed only its own `sessions/` files when it exited.

Not exercised: two VMs running the agent with the same pid at once, whose `sessions/<pid>.json` names would collide. Guests restored from one golden start their processes in the same order, which makes that plausible.

### A link cut during appends

Both guests' paths to the cluster were cut entirely (netem loss 100% on the cluster's traffic) for 330 s, while each appended and fsynced a line a second. A write that had not answered within 30 s was counted failed and the next begun, so during the cut a write was attempted about every 30 s, not every second. Whether a counted failure was refused or only never answered was not told apart. The probe now starts a write on every tick, and reports one that never answered as unacknowledged. The two homes:
- guest A on its home as `billet guest home mount` mounts it;
- guest B on a second mount of the same home with billet's options plus `recover_session=clean`. It was made by a Python script in the guest that read the home's document from the metadata service and called mount(2) itself, so the key went to the kernel alone, as `agentguest.Mount` sends it.

The cluster's state, read from the host:
- **before the cut:** the MDS listed the clients as `open`, and the OSD blocklist was empty;
- **at the end of the cut:** the MDS listed no client, and the blocklist held three entries;
- **eight minutes after the link returned:** it listed one client.

| | Mounted as billet mounts it | With `recover_session=clean` |
|---|---|---|
| The kernel client when the link returned | `mds0 reconnect denied`, `dropping dirty+flushing Fw state`, `session blocklisted`, `rejected session` | the same, then `auto reconnect after blocklisted` and a new monitor session |
| Appends acknowledged / failed or unanswered within 30 s | 64 / 446 | 491 / 11 |
| After the link returned | every append failed, `blocked for 30 s` and then `permission denied`; the mount never answered again | appends resumed 20 s after the link returned |
| Acknowledged appends missing from the file afterwards | 0 | 0 |
| In the file though reported failed | 0 | 9 (2 never landed), no duplicates |

A home mounted without `recover_session` did not recover after the eviction this cut caused: its client was evicted and blocklisted, and the mount stayed dead to the end of the run; unmounting and mounting it again, which would be the way back, was not tried. The MDS's session timeouts were left at their defaults and not recorded, so this says nothing of how short a drop evicts. With `recover_session=clean` the kernel client reconnected by itself; per the kernel's documentation, it discards the dirty state it held and invalidates its caches as it does. What this run shows is narrower: in neither case was an append that had been acknowledged, fsync included, missing from the file read back afterwards. In this one cut, #1155's criterion for item 6 held only with `recover_session=clean`, which `agentguest.Mount` does not pass today. The two arms also differed in how they were mounted (billet's command, against a script calling mount(2)), and each ran once.

After the cut, the harness's `Homes.Revoke` of the home's key timed out ("ceph did not answer"). The volume was then removed with its cluster, so nothing was left. Whether a revoke waits on an evicted client's session was not found.

### What the run changed, and its teardown

Everything the run made was named for it and removed by that name, under ubuntu-01's lock, after both agents were signed out (`claude auth logout`, `codex logout`):
- the guests (destroyed by the harness);
- the cluster's containers and files;
- the session image and its generation;
- the bridge with its DHCP server, its nft table and the ifb devices;
- the session directories on ubuntu-01 and on the shared test host.

None was left afterwards, and none of the guests' root disks. The host's network state was snapshotted before anything was made and diffed after the teardown:

| Compared | Result |
|---|---|
| `ip rule` | identical |
| `nft -s list ruleset` | identical once the production jobs' per-tap chains are set aside (fourteen jobs at the start, two at the end); no rule of the run's left |
| `ip -br link` | only production guests' taps differ |
| `ip route show table all` | only IPv6 router-advertisement expiry counters differ |
| `tc qdisc show` | only the uplink shaper's CAKE rate differs |

A production guest launched while the run's table was loaded got no answer (status 124, dropped) from the host, the LAN, the router and the run's cluster, and completed an HTTPS request to a public address, as before (`TestRealAgentHomeLeavesAProductionGuestsReachAlone`, then without the positive control the test has since added).

### Not measured here

- Everything of #1155 over EFS, which waits for the EFS backend (#1176, #1178), and the direct in-VPC baseline, which needs an in-VPC client the test environment does not allow. AWS's performance table gives a Regional file system ~1 ms for a read operation and ~2.7 ms for a write, in every throughput mode (https://docs.aws.amazon.com/efs/latest/ug/performance.html, read 2026-12-02): AWS's figures, not a measurement here.
- #1155's item 7 (a guest behind the node's forward path reaching a remote public network by the mark), item 9 (a Remote Control session resuming in a VM that lacks the local `.jsonl`), and item 8's symlinked `projects/` beyond the start-ups above. These are filed as #1222.
- A real concurrent Codex refresh, which its JWT-keyed trigger would not let a test force.
- Why each agent's first start after the guests booted was slow (Claude 5.0 s, Codex 22.4 s, unshaped).

## EFS homes: the control plane's half (2026-12-02, a development AWS account, us-west-2)

`TestLiveEFSHomesCheck` (internal/ops/host) and `TestLiveEFSHomes` (internal/app), run against an encrypted EFS file system made for the run with no mount target, and a role the caller could assume whose identity policy allowed `ClientMount` and `ClientWrite` through any access point of the account's; both removed afterwards by id.
- **No policy:** a file system made without one answers `DescribeFileSystemPolicy` with `PolicyNotFound`, and `billet check` refuses it for that.
- **billet's policy, as AWS stores it:** written with `efshome.DenyOnlyPolicy`, it comes back pretty-printed, a single action as a string and several as a list, `Principal` as `{"AWS": "*"}`, conditions as strings; `efshome.JudgePolicy` passes it whole.
- **An owner's access point:** created by billet's own client with the owner's forced uid and gid, root `/homes/<org>/<user>` and creation info `0700`, it is described back `available` with exactly those fields, so `efshome.Spec.Prove` holds it at once (two owners, two access points, uids 1000000000 and 1000000001).
- **A create asked again under its client token** answers `409 AccessPointAlreadyExists` with the existing access point's id in `AccessPointId`, and makes nothing: the file system held two access points after two owners and one repeated create.
- **The mint:** `sts:AssumeRole` on the client role from a caller that is itself an SSO role (role chaining) with a session policy naming one access point returns a credential expiring an hour later; `billet check`'s read-only mint, under a session policy naming an access point that does not exist, is accepted too, so STS judges a session policy's shape and not what it names.

## EFS homes: the tunnel's certificate against efs-utils' (2026-12-02, the shared Linux host)

Before any mount target is reached, the node's tunnel (#1178) was held to efs-utils' own certificate code: `internal/efstunnel/testdata/efsutils_driver.py` ran efs-utils 78cde8d's `create_certificate`, with OpenSSL 3.0.13, its clock and key pinned, for access point `fsap-0123456789abcdef0` on `fs-0123456789abcdef0` in us-west-2 under an example session credential, and `TestTheCertificateCarriesEFSUtilsExtensions` made billet's certificate from the same key, instant and credential.

- **The extensions are the same bytes:** the access point (1.3.6.1.4.1.4843.7.1) and file system (.7.3) as UTF8Strings, and the client authentication (.7.2), with its signature as an OCTET STRING holding the signature's 64 hexadecimal characters as text, not their bytes, its instant as a UTCTime, and the session token explicitly tagged [0].
- **So are the key identifier and the validity:** the SHA-1 of the subject public key's bits, and 15 minutes before the instant to 3 hours after.
- **The test can fail:** with the signed request's `X-Amz-Expires` changed by one second it does.

## EFS homes: an owner's home mounted through the tunnel (2026-12-02, a development AWS account, us-west-2)

`TestLiveEFSHomeForTunnel` (internal/app) and `TestLiveAnOwnersHomeIsTheirsAlone` (internal/efstunnel), against an encrypted file system made for the run, with billet's deny-only policy, one mount target in the development VPC, a security group admitting TCP 2049 from that VPC's range alone, and a client role. Owner A's credential was minted by billet's `EFSHomes` on the operator's machine and handed to the tunnel's test only through the environment of one run as root on ubuntu-01, a host outside AWS that reaches the VPC over Cloudflare WARP. Everything was removed by id afterwards.

- **A's home mounts through the tunnel and is A's:** the kernel's NFS 4.1 client, through `mount(2)` with no mount helper installed, mounted it through billet's tunnel on loopback; its root was mode 0700 and owned by the uid A's access point forces, and a file made in it was that uid's.
- **Refused, each in under 1.5 seconds and never by a timeout:** A's credential on owner B's access point, a certificate naming no access point, and a mount straight to the mount target without TLS.
- **The mount target's TLS:** 1.3, `TLS_AES_256_GCM_SHA384`, a certificate for `*.efs.us-west-2.amazonaws.com` chaining to Amazon Root CA 1, accepted with the file system's own name as the server name.
- **WARP:** the host's socket left from its WARP address, and the security group admitting the VPC's range alone let it in, so the connector's traffic arrives with a source inside the VPC.
- **A mount-target listing** carries `FileSystemId`.

Not measured yet: whether EFS keeps a deleted access point's client token bound to it.

## EFS homes: a workspace guest mounts its home through its node's tunnel (2026-12-04, a development AWS account, us-west-2, ubuntu-01)

`TestRealFirecrackerAGuestMountsItsEFSHomeThroughItsNode` (internal/e2e), on ubuntu-01 in a realsandbox: a real control plane, node wire and Firecracker node, a golden built from a guest image of this billet (main at e75a82fbe, the image made from the verified production generation of 2026-12-03 with this billet, its units and the coding agents), and a guest kernel 6.1.155. Against an encrypted file system made for the run, with billet's deny-only policy, one mount target in the development VPC reached over Cloudflare WARP, a security group admitting TCP 2049 from the VPC's range alone, and the homes client role; all removed by id afterwards. The numbers below are the run of 06:52–07:04 UTC.

**The mint ran outside the run.** An owner chosen at random for each run (so the home was new), and that owner's home minted twice, as a workspace's start and its renewal mint it, by billet's own `EFSHomes` on the operator's machine (`TestLiveEFSHomesForAGuest`, internal/app), each credential an hour's, each delivery checked to be the chosen owner's. The two deliveries reached ubuntu-01 as one root-only 0600 file, removed when the run ended. The control plane's homes were a stand-in handing those deliveries (`workspacectl.WithHomes`); its `Current` accepts every delivery and it serves no probe. The configuration named the EFS backend as a deployment does, so placement was billet's own; the e2e stack runs no configuration validation. Everything after the delivery was billet's: the wire, the node's attacher and tunnel, the namespace's listener and rules, the guest's mount and its receiver.

**Before the run**, a TCP connection to the mount target's port 2049 and a TLS handshake naming the file system were made from a network namespace forwarded and masqueraded out of the host, as a sandboxed node dials: connected in 0.06 s, TLS 1.3 to `*.efs.us-west-2.amazonaws.com`, verified, as from the host itself.

- **The guest mounts its home at its gateway.** A workspace was running 12 s after its create. Its guest's kernel held an nfs4 mount of `<gateway>:/` at `/var/lib/billet/home` with `nosuid,nodev,vers=4.1,hard,proto=tcp,timeo=600,retrans=2,rsize=1048576,wsize=1048576` and `addr` its gateway, its connection to port 2049 leaving from a reserved port, through the listener the node makes inside the workspace's namespace.
- **The receiver's directories, and another uid in them.** The new home held the receiver's `claude/` and `codex/` alone, each 0700 and owned by the uid the access point forces (1000000000). The runner account (uid 1001) made, read, stated and removed a file under `claude/`, the file made as the forced uid.
- **A node restarted under a running guest.** A writer on the home (a line, `sync -f`, every half second, 400 in all) stalled 34.8 s on the hard mount, from its last write before the node process ended to its first after; the port at the gateway refused connections just after the stop and again 30 s later. A replacement process was started under the same name 30.2 s after the stop and registered within 0.5 s. The control plane's renewal reached the replacement's attacher carrying the renewal's credential, and the writer's first write after the stall came 4.3 s after the replacement started. All 400 writes finished with no error. Earlier runs of the same design measured a 34.4 s stall.
- **The home's unmount.** With the coding agent's unit stopped by hand, `billet guest home unmount` took 314 ms and left no nfs4 mount in any of the guest's mount namespaces; what was written before it was there when the home was mounted again. With the agent still running it refused, `device or resource busy`: the unmount is no lazy one. Firecracker suspends no workspace yet ([#514](https://github.com/billet-dev/billet/issues/514)), and a suspend's settle today syncs the home and keeps the agent running, so a suspension's barrier built on this unmount must end the agent first.
- **With every mount target unreachable.** Every mount target dropped inside the sandbox (84 of the tunnel's packets dropped meanwhile), a guest's `mount(2)` on an NFS client of its own was still blocked at a two-minute bound, past the node's 20 s push bound. A workspace's start in that state was asked its home by the plane, its node attached that home for its compute, and it did not run for the 90 s held (a start took 12 s). That the receiver answers nothing within the push bound and the start is asked again is the code's (`pushHomeLocked`, `errHomeUnanswered`), not measured here.

## Folder trust in a home (2026-12-05, the shared Linux host, Claude Code 2.1.331)

For [#1520](https://github.com/billet-dev/billet/issues/1520): what records Claude Code's trust of a folder when its configuration directory is a home's, and how it writes the file that holds it. The pinned 2.1.331 build (`scripts/runner-images/completer/claude-code.pin`, its sum verified), a dummy `ANTHROPIC_API_KEY`, a throwaway `CLAUDE_CONFIG_DIR` and `HOME` each case, a repository at `<dir>/work/acme/test`, the pane read 12 s after the start; `strace -f` for the writes.

- **Where trust is read.** With `CLAUDE_CONFIG_DIR` set, the trust dialog shows for a repository whose entry is only in `$HOME/.claude.json`, and not for one whose entry is in `$CLAUDE_CONFIG_DIR/.claude.json`. The entry is the one the documentation names for trusting a folder by hand (code.claude.com/docs/en/permissions, "What runs before you trust a folder", read 2026-12-04): `projects["<repository root>"].hasTrustDialogAccepted = true`, alone, beside `hasCompletedOnboarding`.
- **Without `CLAUDE_CONFIG_DIR`.** With none set, the trust is read from `$HOME/.claude.json` and locked at `$HOME/.claude.json.lock`; the same entry in `$HOME/.claude/.claude.json` still shows the dialog.
- **A parent does not count.** An entry for `<dir>/work/acme` alone shows the dialog for `<dir>/work/acme/test`, a repository of its own.
- **Unknown keys are kept.** A key Claude Code does not write survived its start, which added keys of its own to the file (`firstStartTime`, `machineID`, `userID` among them).
- **How it writes.** Each write takes `.claude.json.lock` by `mkdir` (setting the lock's time as it holds it), writes `.claude.json.tmp.<pid>.<random>` with `O_EXCL` and renames it over the file, the file read again before each write: a key written by another while it ran survived its writes.
- **What it does about a held lock.** A lock kept fresh by another holder was tried 15 times over 3.2 s, and then the file was written anyway, while the lock was still held. A lock left with a time 8 s old was broken when it was about 10 s old, and one 60 s old at once.

So its lock serializes nothing against Claude Code itself. `billet guest agent trust` takes the same lock and never publishes without it: it holds the directory it made open and sets its time as it holds it, publishes only while the lock is still its own and freshly set and the file is still the one it read (merging again into one Claude Code replaced meanwhile), and reads the file back. Two of billet's own starts therefore never lose each other's trust. It judges another's lock stale only once it has seen it unchanged for 10 s by its own clock, never by comparing its clock with the time a file server stamped on the lock.

End to end in an `ubuntu:24.04` container, `billet guest agent trust` built from the change refused to run as root, wrote the one entry as the workspace's account into a home holding three other keys and kept them, wrote nothing the second time, and Claude Code then started in `/work/acme/test` with no trust dialog, where a home that was never trusted showed it. With no home, the same command given the account's own home wrote the entry into `~/.claude.json`, and Claude Code started there with no `CLAUDE_CONFIG_DIR` showed no trust dialog. No lock was left behind in either.

## Persisted tool directories (2026-12-05, Ceph v20, guest kernel 6.1.155)

[#1339](https://github.com/billet-dev/billet/issues/1339): whether a tool's sign-in made in one of an owner's workspaces is in their next. `TestRealFirecrackerWorkspacesMountTheirOwnersHomesAndNoOneElses` (internal/e2e) on ubuntu-01, in a realsandbox of its own, against a throwaway single-node Ceph cluster (`quay.io/ceph/ceph:v20`) in containers on a private bridge (10.253.39.0/24), its homes volume and provisioning identity the run's own. The deployment declared `server.workspaces.homes.persist: [".aws/sso"]` and allowed `oidc.us-east-1.amazonaws.com` in the workspaces' egress. The golden was a clone of the published x86_64 generation of 2026-12-03 with this branch's billet, guest agent and units (barrier revision 9), and its node registered at wire 89. The image and the test binary were built on ubuntu-01 from one commit fetched by its id (da921ea22 for the run that passed).

- **The start links the entry into the home:** in each workspace of the first owner, and in the other owner's, `~/.aws/sso` was a link to `/var/lib/billet/home/persist/.aws/sso`, and the home kept `persist/.aws/sso` at mode 0700.
- **The tool's own write lands in the owner's home:** AWS CLI 2.43.1, run in the first owner's first workspace as the runner account with a throwaway sso-session (a start URL that is no one's) and `--use-device-code`, cached one new file in `~/.aws/sso/cache` through the link. How the CLI ended was not kept on a pass.
- **The owner's other workspaces read it:** the owner's second workspace, running beside the first, read the same file with the same digest through its own link, and so did a third workspace, created only after the sign-in, whose start linked the entry again without emptying it. No workspace recorded its home persisting nothing (`home_persist_refusal` empty in all four).
- **Another owner's does not read the test's own file:** the other owner's workspace wrote and read its own `~/.aws/sso` through its own home's link, and `stat` of the marker file the test wrote beside the CLI's answered `No such file or directory`. This run did not look there for the file the CLI cached.
- **The CLI's default grant caches nothing for a start URL that is no one's:** in the first run (17:49 UTC), `aws sso login --no-browser` in the guest answered `InvalidRequestException` at `RegisterClient`, and nothing was cached. On the Mac, `amazon/aws-cli` 2.43.3 did the same without `--use-device-code`; with it, it cached one file at mode 0600 and was refused at `StartDeviceAuthorization`. This proves the CLI's own write through the link, not a signed-in session.
- **A long command line wraps at the terminal's width:** the second run's harness read a command's end from the guest's echo of the typed line, which its line editor had wrapped at the marker's `$?` (`$\r$?`). The reader now takes the end only as the marker followed by a status in digits.

The third run held ubuntu-01's lock from 18:09:30 to 18:26:00 UTC, the test passing in 402 s. The test was made to check and log more after it (the other owner's workspace held to every file the CLI cached, what the CLI said, each cached file's mode), with no window left to run it: [#1547](https://github.com/billet-dev/billet/issues/1547). Its teardown removed the cluster's four containers, the bridge, the image `p39-homes` and its generation, by name. Production was read before and after each window: only the four containers' overlay mounts and the run's own image were gone. The three `rbd rm` failures its cleanup printed were ENOENT for workspace volumes the plane had already removed.
