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

- A Firecracker guest mounting its home with the kernel client. That needs a guest kernel built from these configs and a workspace's launch path (#509), and the host's own kernel client was not loaded on the shared host.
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

Not measured yet: whether EFS keeps a deleted access point's client token bound to it, and a home seen from inside a workspace's guest, through its namespace's listener, which follows the node's attacher.
