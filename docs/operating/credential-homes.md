# Credential homes and the agent's own authentication

A workspace's agent signs in as its user, never as billet. A user with a subscription signs in through the agent's own flow, once, and the agent keeps that login in the user's credential home: a CephFS directory that only that user's workspaces mount, and that billet never reads. A user with an API key or a setup token keeps it as a workspace secret (`ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`), which reaches the agent's environment over the secrets' channel, never the guest's metadata; a Bedrock credential minted per workspace is [#1218](https://github.com/billet-dev/billet/issues/1218). The decision is [ADR-017](../reference/decisions/adr-017-workspaces.md); what it rests on was measured in [Credential homes](../reference/records/credential-homes.md).

What this page sets up is what the control plane needs to provision every owner's home and revoke each workspace's key, and what a workspace node needs to carry its guests to the cluster; `billet check` proves both, each on its own host.

## How a home is kept apart

Each home is a CephFS subvolume of its own, in its own RADOS namespace, and each workspace VMM that mounts it has a cephx key of its own (#513). The cluster must run Ceph 20 or later: its volumes module puts a home's group in the namespace's name, and on 19 one group's identity could be given a key to another group's home (measured; `billet check` refuses an older manager and the node refuses such a home). The key's caps name that subvolume's path for the MDS and that namespace for the OSDs, and nothing else. The guest holds the key, and guest root can speak to the cluster directly, so the storage service is what refuses one user another's home, through the filesystem and through objects alike. Before the control plane hands a key to a node, it reads the key's caps back and refuses one that is not exactly those three.

The control plane alone provisions homes ([#1157](https://github.com/billet-dev/billet/issues/1157)): it holds the identity that creates a home and authorizes, reads back and revokes its keys, on its own host. It sends each key to the one node whose workspace mounts it, on the node wire's mutual TLS, as a credential every rendering but the wire's redacts; that node hands it to its guest's root receiver over vsock and keeps no copy. A workspace node, at any site, holds nothing that could create, read or revoke another owner's home. The key is never in the ledger, the guest's metadata, argv, a log or a file. A node refuses a key whose name is not its compute's, and one naming a monitor outside its `node.ceph.homes.public_network`.

A home's name comes from the deployment and the user's GitHub ids, never from a login, so a renamed account does not take its old home along.

## Setting it up

The host role does steps 1 to 4 on the control plane's host when `billet_config` names `server.workspaces.homes.cephfs`, the host administers its Ceph (`billet_ceph_enabled`, as a single-host deployment's does), and the inventory sets `billet_ceph_homes_pool_quota_gib`; it installs the provisioning identity's keyring there, and on no workspace node. For a control plane on a host that does not administer the cluster, run steps 1 to 4 with an administrator's key and install the keyring on the control plane's host. By hand it is:

1. **A CephFS volume of this deployment's own, marked as billet's.** `ceph fs volume create homes` (cephadm deploys its MDS), then, on its metadata pool and every data pool, `ceph osd pool application set <pool> cephfs billet_homes billet` (`billet` being the group). The provisioning identity's caps cannot require namespace isolation, so a host that lost that key could create an unisolated subvolume and be given a key to every object in the volume's pools, which must then hold only this deployment's homes. Files at a volume's root are in no listing the identity can read, so the mark is the evidence that the volume was made for these homes; only an administrator can set it, and the provisioning identity is refused (measured). `billet check` and every home's provisioning require the mark on every pool, and that the volume holds this group and no other and no subvolume outside a group. The host role marks a volume it creates, and records the create first (`config-key billet/homes/creating/<volume>`) so a converge that stops before the marks are set is finished by the next one; it refuses any other existing volume without the mark, and an existing volume is marked by hand only if it holds nothing else. Volume names hold neither `-` nor `_`, for the reason groups do (below).
2. **A quota on every data pool the volume has.** `ceph osd pool set-quota cephfs.homes.data max_bytes <bytes>`. A home's own quota is enforced by its client, which is the guest, and raw writes pass it; the pool's quota is what keeps every home together short of the image and cache pools. It is checked against statistics, so a burst can pass it by a few hundred MiB before the pool is flagged full. When it is full, every home's writes stop, not only the one that filled it.
3. **A subvolume group.** `ceph fs subvolumegroup create homes billet`. The provisioning identity's caps name the volume and the group, and a home key is `client.billet-home-<volume>-<group>-<home>`. A volume or a group is letters, digits and `.`, with neither `-` nor `_`: a dash would make one prefix the start of another's, and an underscore would let two groups share a home's RADOS namespace (`fsvolumens__<group>_<home>`).
4. **The provisioning identity**, one per volume and group, `client.billet-homes-<volume>-<group>` unless `server.workspaces.homes.cephfs.user` names another, with exactly these caps (`homes` and `billet` being the volume and the group). Two deployments never share one: an identity whose caps were set for the other would hand it this one's homes under a key both hold. The host role creates it with exactly these caps, or finds it with them, through `get-or-create`, which refuses an identity of that name with any other caps; it never changes an existing identity's caps, since whoever holds that key would be handed these homes' keys, and it refuses `admin` and the node's rbd identity before anything else.

   ```bash
   umask 077
   ceph auth get-or-create client.billet-homes-homes-billet \
     mon 'allow r, allow command "auth get" with entity prefix client.billet-home-homes-billet-' \
     mgr 'allow command "fs subvolume create" with vol_name=homes group_name=billet, allow command "fs subvolume info" with vol_name=homes group_name=billet, allow command "fs subvolume authorize" with vol_name=homes group_name=billet auth_id prefix billet-home-homes-billet-, allow command "fs subvolume deauthorize" with vol_name=homes group_name=billet, allow command "fs subvolume evict" with vol_name=homes group_name=billet, allow command "fs subvolumegroup getpath" with vol_name=homes group_name=billet, allow command "fs subvolumegroup ls" with vol_name=homes, allow command "fs subvolume ls" with vol_name=homes' \
     > /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new &&
     chgrp billet /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new &&
     chmod 0640 /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new &&
     mv /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new /etc/ceph/ceph.client.billet-homes-homes-billet.keyring
   ```

   On the control plane's host, root's and readable by the service account's group (`billet` here), whose control plane reads it, and by nothing else. Not `-o`: the ceph command truncates that file before it fails, so a refused `get-or-create` (an identity of that name with other caps) leaves an empty keyring where a working one was. `authorize` is confined to the homes' keys by `auth_id prefix`: without it, `authorize --tenant_id … --allow-existing-id` hands the caller an existing entity's key, `client.admin`'s included (measured). The identity can create, inspect, authorize, deauthorize and evict homes in that group of that volume, read back the keys it minted there, and list the volume's groups and ungrouped subvolumes. It cannot remove a home, read any other key, or reach another group or volume.
5. **The control plane's config.** `billet init homes --backend cephfs --fs homes --group billet --keyring-path /etc/ceph/ceph.client.billet-homes-homes-billet.keyring` prints the `homes:` block, with the identity and size `billet.yaml` defaults to written out; under `server.workspaces` it reads:

   ```yaml
   server:
     workspaces:
       homes:
         backend: cephfs
         cephfs:
           fs: homes
           group: billet
           keyring_path: /etc/ceph/ceph.client.billet-homes-homes-billet.keyring
   ```

6. **Each workspace node's config**, its guests' reach and nothing else:

   ```yaml
   node:
     ceph:
       image_pool: billet-images
       cache_pool: billet-cache
       homes:
         public_network: [10.20.0.0/24]
   ```

   `public_network` is the cluster's public network: where a guest carrying a home reaches its monitors, MDS and OSDs. A node whose `node.ceph.homes` still names `fs`, `group`, `user`, `keyring_path` or `size` is refused, naming where they moved; remove the provisioning identity's keyring from every workspace node. See the [configuration reference](../reference/configuration.md) for the rest of both blocks.

## The guest's network

A guest is denied every internal address by the host role's guard, the Ceph network included. A guest carrying a home has a rule of its own that marks its packets to `public_network` on Ceph's ports (3300, 6789 and 6800 to 7568), and the guard admits exactly those marked packets, in its `input` chain for a daemon on this host and in `forward` for one on another. Nothing a guest does can set that mark. A job's guest never has the rule. Neither rule ever opens a guest network, however broad `public_network` is, and the guard drops an unmarked packet to the storage network before it accepts established flows, because the kernel's connection tracker does not bind a flow to the interface that opened it.

A node refuses to give a guest a home on a host whose guard does not have the whole rule, an exclusion covering that guest's own network, and the unmarked drop ahead of the accept of established flows; a guard converged with an older collection has the rule's comment and not all of that. The drop must match every unmarked packet to the storage network on Ceph's ports: one narrowed to new connections, to one interface or by a rate limit, one that excludes a network the storage rule does not, one that exempts part of a storage network that is not one of this node's own bridges' networks, or one whose exclusions together cover a whole storage network, or one placed after any rule that accepts, returns, jumps or does anything billet does not read, is refused. So is a guard whose `input` or `forward` chain is not a filter chain on its own hook, or whose table carries a flag such as `dormant`, since its rules then filter nothing. Whenever a node puts a running guest's rules back (after its own restart, after a flush, after a firewall service replaced them) it proves the guard again, and on a guard that no longer proves it the rules go back refusing the storage network on Ceph's ports, ahead of the guest's list and the host's addresses: the guest keeps running, closed to its home by its own rules whatever the guard holds, until the host is converged, when the node's next sweep finds the guard proving it and gives the network back. Converge the host with the collection from this release after setting `node.ceph.homes`; the guard reads `public_network` from the same block.

A workspace's packets leave by its own veth (`bw-*`), which none of those rules match, so the guard has one more: it drops every unmarked packet from a workspace's veth to the storage network on Ceph's ports, ahead of the accept of established flows (`billet workspace storage unmarked`). It is written in the same transaction as `public_network`'s set, so widening the network never leaves a running workspace able to reach the new part. While the host has a storage network and its guard lacks that rule, or the guard's table cannot be read, a node makes no host rules for workspaces and starts none; the rules already in force stay as they are until a converge brings the rule.

## What `billet check` says

On the control plane's host:

```text
homes    client.billet-homes-homes-billet -> volume homes, group billet, 1GiB each
         data pool cephfs.homes.data: quota 512GiB
         a home names monitors [10.20.0.5:3300 10.20.0.6:3300], which each workspace node's node.ceph.homes.public_network must hold
```

It fails when the ceph client is not installed, when the keyring cannot be read by the account `billet check` runs as, when the volume or the group cannot be read, when a pool of the volume does not carry billet's mark for this group, when the volume holds another group or a subvolume outside a group, when a data pool has no quota, when a manager runs a release older than 20, when a monitor has no msgr2 address, and when the provisioning identity is wider than the caps above: it can read `client.admin`'s key, list every entity, read a key just outside its homes' prefix, reach a group just past its own, authorize a key outside its prefix, or list every volume. Anything it could not tell fails the check too. A maintenance probe asks the cluster nothing and says so.

On a workspace node it says only the reach, `homes    a guest carrying its owner's home reaches [10.20.0.0/24]; the control plane provisions every home`, and the egress check proves the guard's rule.

## Revoking a key

The control plane records each compute's key as owed its revocation, in the ledger, before it authorizes the key ([#1214](https://github.com/billet-dev/billet/issues/1214)): the compute, the owner by GitHub's ids, and where the key is given (the cluster by its fsid, the volume and the group). Once the compute is proved gone, on whatever proof closed it (a node's confirmation that its VMM stopped, two absences across the grace, your assertion for a decommissioned host, a start that proved nothing began, or a suspend), the control plane's next pass revokes the key and records it revoked. It never revokes on a timer, and never a key whose compute may still run. No node is relied on to revoke: a node that is lost, whose state directory was wiped, or that runs a billet older than this one leaves nothing behind, because the control plane revokes on the compute's proof whatever its node did. A revocation that fails is asked again after a backoff of 30 seconds, doubling up to five minutes. A key given at a place the control plane no longer reaches (its homes' cluster, volume or group changed) is could-not-tell, held owed, as is every owed key while `server.workspaces.homes.cephfs` is removed: the controller's log says how many each pass, and `billet check` on its host how many keys are owed in all ([#1280](https://github.com/billet-dev/billet/issues/1280) is a command to list and settle them one by one). Put the block back, or revoke each by hand with an administrator's key, first proving the cluster is the one the key was given on (`ceph fsid`) and its compute gone, since the cluster's list holds running workspaces' keys too (`ceph fs subvolume deauthorize <volume> <home> <entity> --group_name <group>`, then `ceph fs subvolume evict … --auth_id <entity>`; the entity is `billet-home-<volume>-<group>-<home>-<compute>`, `<home>` being `h` and 32 hex digits, which `ceph auth ls | grep billet-home-` lists).

Revoking a compute's key removes it, evicts the sessions mounted at the home's root, and then proves the key is gone. It does not end a session whose guest mounted a directory inside the home (the volumes module evicts by the root a client reported), nor the tickets a RADOS client already holds, which lapse within an hour; fencing those takes an MDS-capable identity the control plane does not hold. A workspace's destruction ends its sessions, which is why a compute's key is revoked once its VMM is proved gone.

A key a node provisioned itself, with a billet from before the control plane provisioned homes, has no row in the ledger; homes were turned on nowhere before this release, so there is none. A node record of one (`<node.state_dir>/homes/<compute>.json` naming a cluster rather than the control plane) is could-not-tell: that compute's destroy does not complete, and the node's sweep passes over it each time, until an operator, with the node stopped, revokes the compute's key on that cluster (`ceph auth rm client.<entity>`), removes the record and starts the node.

**After a ledger restore** (`billet local restore` or `recover` from an archive older than some starts), a key made after the archive was taken has no row, so nothing revokes it: list the keys with an administrator's key (`ceph auth ls | grep billet-home-<volume>-<group>-`), and for each whose compute (the last 32 hex digits of its name) the restored ledger has no row for, find that compute's VMM before you revoke anything: a compute the archive never saw may be a workspace started since, and still running. Deauthorize a key only once its compute is proved gone, by its node listing no instance of that id (`billet workspaces` names the node a compute ran on while the ledger knew it) or by your assertion that its host is decommissioned ([#1279](https://github.com/billet-dev/billet/issues/1279) is a sweep that would do this on the same proofs). A key reaches only its owner's own home, so a key left this way is one its owner's guest held.

**Moving provisioning off the nodes.** A workspace node converged with an earlier collection has the provisioning identity's keyring (`/etc/ceph/ceph.client.billet-homes-<volume>-<group>.keyring`). Remove it from every workspace node, and rotate the identity so no copy of the old key still works: `ceph auth rm client.billet-homes-<volume>-<group>`, then converge the control plane's host, whose role makes it again with exactly its caps and installs the new keyring there. Every host that may run the controller, a standby included, needs the ceph client and that keyring: a controller without the client does not start, and one that cannot read the keyring starts no workspace and revokes no key until it can; the role installs them only on a host that administers its Ceph, so install them by hand on any other. `billet check` opens the keyring as the account it runs as: run it as the service account (`sudo -u billet billet check`) to prove that account reads it.

**The provisioning identity's key is its cluster's alone.** Never import it into a second cluster, and name the homes cluster's monitors by address in its `ceph.conf`, not by a name a resolver could answer with another cluster's. The ceph client binds a command to its cluster only through the monitors the conf names and the identity's key, so a second cluster that held the same key at an address the conf names could answer a revocation's proof for the first.

An EFS home has no such obligation: its credential is minted for one access point and an hour and lives in its node's memory alone, so a lost node's credential lapses within that hour ([EFS homes](../deploying/efs-homes.md)).

## Persisted tool directories

A home keeps the agents' own configuration (`claude/`, and `codex/`'s login), and anything else a tool caches lives on the workspace's own disk and ends with it. `server.workspaces.homes.persist` names more directories for the home to keep ([#1339](https://github.com/billet-dev/billet/issues/1339)), so a tool's sign-in made in one workspace is there in its owner's next, on any node, as it is across terminals on a developer's own machine:

```yaml
server:
  workspaces:
    homes:
      backend: efs   # or cephfs
      persist: [.aws/sso]
```

Each entry is a path under the workspace account's `~`. Its first case is the AWS CLI v2's sign-in through IAM Identity Center: its token cache is at `~/.aws/sso/cache`, a path no setting moves, and a sign-in lasts the access portal's session (8 hours by default), renewed by its refresh token. When a workspace starts, once its home is mounted and before its terminal or its agent, the guest makes `persist/<entry>` in the home (0700) and links `~/<entry>` to it, as the workspace's account and never as root. It makes nothing through a link in either path. Something the account already has at `~/<entry>` (a directory its golden's warm-up made, say) is kept, never replaced, and that entry is not persisted; the guest's log says so. Only `persist/` is written in the home, never the agents' directories. An entry is refused at load if it is absolute, begins with `~`, holds an empty, `.` or `..` component or a control character, is named twice, is inside another entry, or is at, beneath or above a path billet sets itself (`.claude`, `.codex`, `.ssh`, `.gitconfig`, `.git-credentials`, `.billet`) or the AWS CLI's `.aws/credentials` or `.aws/config`; at most 16, each at most 256 bytes. What persists of the CLI is its SSO cache, a sign-in that expires: never long-lived keys, which belong in a workspace secret if anywhere, and never one workspace's profiles imposed on every other, so `.aws` itself is refused.

A workspace started on a node older than wire 87, or from a golden captured by a billet before the guest's barrier revision 9, starts all the same, with each such directory on its own disk, and its `billet workspaces show` and `billet ws show` say why under `persisted:` (`home persists nothing: …`), naming the golden to rebuild. A resume keeps what its first start linked. Removing an entry from the list stops new workspaces linking it; what the home already keeps under `persist/` stays there until the owner removes it.

**What a persisted credential reaches.** Each owner's persisted directories are in that owner's own home, beside their agents' login, and no other owner's workspace mounts them. A sign-in kept there is the owner's in every workspace of theirs: every workspace they open, every scheduled run ([#1321](https://github.com/billet-dev/billet/issues/1321)), and the terminal of anyone they share a workspace with as a collaborator ([#1322](https://github.com/billet-dev/billet/issues/1322)), who runs as the workspace's account beside the home. That is already true of the agent's own login. Persist only what you would let each of those use: a role a scheduled run should not assume, or a collaborator should not hold, should not be signed in to from a workspace whose home persists it.

## Model credentials

A control plane with `server.agent_auth.bedrock` mints a Bedrock credential for a workspace by assuming the role its owner names, for an hour at most, with an external id billet derives from the deployment and the owner. The owner's role trusts the control plane's AWS principal and requires that id, so naming someone else's role fails at that role. [Credential homes](../reference/records/credential-homes.md) has the trust policy.

In the guest, an API key or a setup token is a workspace secret, which the coding agent's start puts in the agent's environment (`billet guest agent start`). The metadata key helper that #984 shipped is gone (ADR-043). Delivering a Bedrock credential to a running agent, renewed before it expires, is [#1218](https://github.com/billet-dev/billet/issues/1218).
