# Credential homes and the agent's own authentication

A workspace's agent signs in as its user, never as billet. A user with a subscription signs in through the agent's own flow, once, and the agent keeps that login in the user's credential home: a CephFS directory that only that user's workspaces mount, and that billet never reads. A user with an API key or a setup token keeps it as a workspace secret (`ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`), which reaches the agent's environment over the secrets' channel, never the guest's metadata; a Bedrock credential minted per workspace is [#1218](https://github.com/billet-dev/billet/issues/1218). The decision is [ADR-017](../reference/decisions/adr-017-workspaces.md); what it rests on was measured in [Credential homes](../reference/records/credential-homes.md).

Workspaces themselves are not here yet (#509). What this page sets up is what a node needs before one can mount a home, and `billet check` proves it today.

## How a home is kept apart

Each home is a CephFS subvolume of its own, in its own RADOS namespace, and each workspace VMM that mounts it has a cephx key of its own (#513). The cluster must run Ceph 20 or later: its volumes module puts a home's group in the namespace's name, and on 19 one group's identity could be given a key to another group's home (measured; `billet check` refuses an older manager and the node refuses such a home). The key's caps name that subvolume's path for the MDS and that namespace for the OSDs, and nothing else. The guest holds the key, and guest root can speak to the cluster directly, so the storage service is what refuses one user another's home, through the filesystem and through objects alike. Before a node hands a key to a guest, it reads the key's caps back and refuses one that is not exactly those three.

The key never leaves the node except to that one guest's root receiver, over vsock, which mounts it. It is not in the ledger, on the node wire, in the guest's metadata, in argv or in a file.

A home's name comes from the deployment and the user's GitHub ids, never from a login, so a renamed account does not take its old home along.

## Setting it up

The host role does all of this when `billet_config` names `node.ceph.homes` and the inventory sets `billet_ceph_homes_pool_quota_gib`. By hand it is:

1. **A CephFS volume of this deployment's own, marked as billet's.** `ceph fs volume create homes` (cephadm deploys its MDS), then, on its metadata pool and every data pool, `ceph osd pool application set <pool> cephfs billet_homes billet` (`billet` being the group). The provisioning identity's caps cannot require namespace isolation, so a node that lost that key could create an unisolated subvolume and be given a key to every object in the volume's pools, which must then hold only this deployment's homes. Files at a volume's root are in no listing the node can read, so the mark is the evidence that the volume was made for these homes; only an administrator can set it, and the provisioning identity is refused (measured). `billet check` and every home's provisioning require the mark on every pool, and that the volume holds this group and no other and no subvolume outside a group. The host role marks a volume it creates, and records the create first (`config-key billet/homes/creating/<volume>`) so a converge that stops before the marks are set is finished by the next one; it refuses any other existing volume without the mark, and an existing volume is marked by hand only if it holds nothing else. Volume names hold neither `-` nor `_`, for the reason groups do (below).
2. **A quota on every data pool the volume has.** `ceph osd pool set-quota cephfs.homes.data max_bytes <bytes>`. A home's own quota is enforced by its client, which is the guest, and raw writes pass it; the pool's quota is what keeps every home together short of the image and cache pools. It is checked against statistics, so a burst can pass it by a few hundred MiB before the pool is flagged full. When it is full, every home's writes stop, not only the one that filled it.
3. **A subvolume group.** `ceph fs subvolumegroup create homes billet`. The provisioning identity's caps name the volume and the group, and a home key is `client.billet-home-<volume>-<group>-<home>`. A volume or a group is letters, digits and `.`, with neither `-` nor `_`: a dash would make one prefix the start of another's, and an underscore would let two groups share a home's RADOS namespace (`fsvolumens__<group>_<home>`).
4. **The provisioning identity**, one per volume and group, `client.billet-homes-<volume>-<group>` unless `node.ceph.homes.user` names another, with exactly these caps (`homes` and `billet` being the volume and the group). Two deployments never share one: an identity whose caps were set for the other would hand it this one's homes under a key both hold. The host role creates it with exactly these caps, or finds it with them, through `get-or-create`, which refuses an identity of that name with any other caps; it never changes an existing identity's caps, since whoever holds that key would be handed these homes' keys, and it refuses `admin` and the node's rbd identity before anything else.

   ```bash
   umask 077
   ceph auth get-or-create client.billet-homes-homes-billet \
     mon 'allow r, allow command "auth get" with entity prefix client.billet-home-homes-billet-' \
     mgr 'allow command "fs subvolume create" with vol_name=homes group_name=billet, allow command "fs subvolume info" with vol_name=homes group_name=billet, allow command "fs subvolume authorize" with vol_name=homes group_name=billet auth_id prefix billet-home-homes-billet-, allow command "fs subvolume deauthorize" with vol_name=homes group_name=billet, allow command "fs subvolume evict" with vol_name=homes group_name=billet, allow command "fs subvolumegroup getpath" with vol_name=homes group_name=billet, allow command "fs subvolumegroup ls" with vol_name=homes, allow command "fs subvolume ls" with vol_name=homes' \
     > /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new &&
     mv /etc/ceph/ceph.client.billet-homes-homes-billet.keyring.new /etc/ceph/ceph.client.billet-homes-homes-billet.keyring
   ```

   Not `-o`: the ceph command truncates that file before it fails, so a refused `get-or-create` (an identity of that name with other caps) leaves an empty keyring where a working one was. `authorize` is confined to the homes' keys by `auth_id prefix`: without it, `authorize --tenant_id … --allow-existing-id` hands the caller an existing entity's key, `client.admin`'s included (measured). The identity can create, inspect, authorize, deauthorize and evict homes in that group of that volume, read back the keys it minted there, and list the volume's groups and ungrouped subvolumes. It cannot remove a home, read any other key, or reach another group or volume.
5. **The node's config:**

   ```yaml
   node:
     ceph:
       image_pool: billet-images
       cache_pool: billet-cache
       homes:
         fs: homes
         group: billet
         public_network: [10.20.0.0/24]
   ```

   `public_network` is the cluster's public network: where a guest carrying a home reaches its monitors, MDS and OSDs. See the [configuration reference](../reference/configuration.md) for the rest of the block.

## The guest's network

A guest is denied every internal address by the host role's guard, the Ceph network included. A guest carrying a home has a rule of its own that marks its packets to `public_network` on Ceph's ports (3300, 6789 and 6800 to 7568), and the guard admits exactly those marked packets, in its `input` chain for a daemon on this host and in `forward` for one on another. Nothing a guest does can set that mark. A job's guest never has the rule. Neither rule ever opens a guest network, however broad `public_network` is, and the guard drops an unmarked packet to the storage network before it accepts established flows, because the kernel's connection tracker does not bind a flow to the interface that opened it.

A node refuses to give a guest a home on a host whose guard does not have the whole rule, an exclusion covering that guest's own network, and the unmarked drop ahead of the accept of established flows; a guard converged with an older collection has the rule's comment and not all of that. The drop must match every unmarked packet to the storage network on Ceph's ports: one narrowed to new connections, to one interface or by a rate limit, one that excludes a network the storage rule does not, one that exempts part of a storage network that is not one of this node's own bridges' networks, or one whose exclusions together cover a whole storage network, or one placed after any rule that accepts, returns, jumps or does anything billet does not read, is refused. So is a guard whose `input` or `forward` chain is not a filter chain on its own hook, or whose table carries a flag such as `dormant`, since its rules then filter nothing. Whenever a node puts a running guest's rules back (after its own restart, after a flush, after a firewall service replaced them) it proves the guard again, and on a guard that no longer proves it the rules go back refusing the storage network on Ceph's ports, ahead of the guest's list and the host's addresses: the guest keeps running, closed to its home by its own rules whatever the guard holds, until the host is converged, when the node's next sweep finds the guard proving it and gives the network back. Converge the host with the collection from this release after setting `node.ceph.homes`; the guard reads `public_network` from the same block.

A workspace's packets leave by its own veth (`bw-*`), which none of those rules match, so the guard has one more: it drops every unmarked packet from a workspace's veth to the storage network on Ceph's ports, ahead of the accept of established flows (`billet workspace storage unmarked`). It is written in the same transaction as `public_network`'s set, so widening the network never leaves a running workspace able to reach the new part. While the host has a storage network and its guard lacks that rule, or the guard's table cannot be read, a node makes no host rules for workspaces and starts none; the rules already in force stay as they are until a converge brings the rule.

## What `billet check` says

```text
homes    client.billet-homes-homes-billet -> volume homes, group billet, 1GiB each
         data pool cephfs.homes.data: quota 512GiB
         a guest reaches monitors [10.20.0.5:3300 10.20.0.6:3300] inside [10.20.0.0/24]
```

It fails when the volume or the group cannot be read, when a pool of the volume does not carry billet's mark for this group, when the volume holds another group or a subvolume outside a group, when a data pool has no quota, when a manager runs a release older than 20, when a monitor is outside `public_network` or has no msgr2 address, and when the provisioning identity is wider than the caps above: it can read `client.admin`'s key, list every entity, read a key just outside its homes' prefix, reach a group just past its own, authorize a key outside its prefix, or list every volume. Anything it could not tell fails the check too.

## Revoking a key

Revoking a compute's key removes it, evicts the sessions mounted at the home's root, and then proves the key is gone. It does not end a session whose guest mounted a directory inside the home (the volumes module evicts by the root a client reported), nor the tickets a RADOS client already holds, which lapse within an hour; fencing those takes an MDS-capable identity a node does not hold. A workspace's destruction ends its sessions, so a compute's key is revoked once its VMM is proved gone, by its node, from the node's own record of what it gave ([Workspaces](workspaces.md)).

## Model credentials

A control plane with `server.agent_auth.bedrock` mints a Bedrock credential for a workspace by assuming the role its owner names, for an hour at most, with an external id billet derives from the deployment and the owner. The owner's role trusts the control plane's AWS principal and requires that id, so naming someone else's role fails at that role. [Credential homes](../reference/records/credential-homes.md) has the trust policy.

In the guest, an API key or a setup token is a workspace secret, which the coding agent's start puts in the agent's environment (`billet guest agent start`). The metadata key helper that #984 shipped is gone (ADR-043). Delivering a Bedrock credential to a running agent, renewed before it expires, is [#1218](https://github.com/billet-dev/billet/issues/1218).
