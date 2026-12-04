# EFS homes

A workspace's agent keeps its configuration and its conversations in its owner's **credential home**, which outlives every workspace the owner opens ([ADR-017](../reference/decisions/adr-017-workspaces.md)). A deployment keeps every owner's home on one backend, `server.workspaces.homes`: one CephFS volume the control plane provisions (`cephfs`, [Credential homes](../operating/credential-homes.md)), or one EFS file system the control plane provisions (`efs`). This page sets up `efs`.

A real workspace guest was proved on 2026-12-04 to mount its owner's EFS home through its node's tunnel, to keep it through a restart of its node, and to wait rather than start without it ([credential homes record](../reference/records/credential-homes.md), [#1262](https://github.com/billet-dev/billet/issues/1262)).

## What keeps one owner's home from another's

- **One access point per owner**, made by the control plane at the owner's first workspace: it forces a uid and gid the ledger allocates (never shared, never freed) and roots the owner at `/homes/<org id>/<user id>`, created 0700. The control plane reads it back and uses it only once it is exactly that, and proves it again at every start.
- **A deny-only file-system policy**: no access without TLS, without an access point, as root, other than through a mount target, or through EFS's own endpoints. A file system with no policy admits any client that reaches a mount target, so the control plane and `billet check` refuse one.
- **A credential per workspace, for one access point and an hour**: the control plane assumes the homes client role under a session policy naming that owner's access point alone, and renews it every half hour. The node holds it in memory; the guest never sees it.
- **The node's tunnel**: the guest mounts its home with its kernel's NFS 4.1 client at its own gateway, where the node carries it over TLS to a mount target under that credential, from a reserved port only, and only to the file system its own `node.efs_homes` names. The guest holds no credential, and the tunnel is closed once the workspace's VMM is gone. Measured from a host against a real mount target on 2026-12-02 ([credential homes record](../reference/records/credential-homes.md)): an owner's home mounts 0700 under their uid, and their credential on another owner's access point, a mount naming no access point and a mount without TLS are each refused. Measured from a real workspace guest on 2026-12-04 ([#1262](https://github.com/billet-dev/billet/issues/1262)): its kernel mounts the home at its gateway through its namespace's listener; a node restarted under it leaves its writes waiting on the hard mount, and they resume with no error after the new process registers and the control plane's renewal reaches it; and with the mount targets unreachable, a mount blocks and a start waits rather than run without its home.

## Setting it up

Each step reads what the one before wrote. Run them in order.

1. **Turn the homes on in the Terraform root.** In a root over billet's module, set `enable_homes = true` and re-export the module's `homes_file_system_id`, `homes_region`, `homes_client_role_arn` and `homes_mount_target_ips` as outputs of your own root, since `terraform output -json` prints a root's outputs alone; with `billet init hybrid`, generate with `--homes efs`, which sets it, re-exports them, and declares `homes_client_cidrs` as a variable of the generated root, so a connector's range set in `terraform/homes.auto.tfvars`, which every plan and apply there reads, survives the next render. If workspace nodes outside AWS reach the VPC through a WARP or cloudflared connector whose traffic arrives from its own range rather than the VPC's, name that range in `homes_client_cidrs` (over WARP it arrives from inside the VPC, measured 2026-12-02, and needs nothing).

2. **Apply it, and save its outputs.**

   ```bash
   terraform -chdir=terraform apply
   terraform -chdir=terraform output -json > outputs.json
   ```

   The module makes an encrypted file system with billet's deny-only policy, a mount target in the deployment's subnet admitting NFS from the VPC and `homes_client_cidrs` alone, the homes client role trusting the controller's role alone, the controller's grant to make access points and mint, and a daily backup kept 35 days. It makes no access point: those are the control plane's, one per owner. The controller's grant and the client role's trust land on the role the co-located controller runs with, the fleet's node role, and any host carrying that role could mint any owner's home credential: attach the fleet's instance profile to the controller alone. Every policy but AWS Backup's role's is billet's generator's (`billet init iam` prints the controller's grant, and `billet init iam --homes-client` the client role's); AWS Backup's is the EFS part of AWS's own, scoped to this file system and vault, and whether AWS Backup's reads satisfy the deny-only policy's TLS denial is not yet measured.

3. **Print the homes block from the outputs.**

   ```bash
   billet init homes --backend efs --terraform-output outputs.json
   ```

   It prints the `homes:` block with the file system, region and client role the apply wrote, checked as `billet.yaml` is, so no id is copied by hand. It refuses outputs from an apply with the homes off.

4. **Put it in the control plane's `billet.yaml`**, under `server.workspaces`, beside that block's `golden_images` and `network`:

   ```yaml
   server:
     workspaces:
       golden_images: [...]
       network: {...}
       homes:
         backend: efs
         efs:
           region: us-west-2
           file_system_id: fs-0123456789abcdef0
           client_role_arn: arn:aws:iam::123456789012:role/acme-ci-homes-client
   ```

   Owners' uids come from `1000000000` to `1999999999` unless `uid_range` says otherwise; billet refuses a range overlapping the guest image's own accounts and subordinate ids, or holding `2000000000`, which billet's own check access point forces and no owner may have.

5. **Let workspace nodes reach the mount targets, and name the file system in each one's configuration.** A node in the VPC reaches them already. A node outside AWS reaches them through the collection's `warp_connector` or `cloudflared_connector` role ([Reaching hosts](reaching-hosts.md)); the `homes_mount_target_ips` output lists the addresses it must reach on TCP 2049. Each workspace node's `billet.yaml` names the same file system, which is the only one its tunnels carry a home to ([`node.efs_homes`](../reference/configuration.md)):

   ```yaml
   node:
     efs_homes:
       region: us-west-2
       file_system_id: fs-0123456789abcdef0
   ```

   Upgrade the control plane first: a node naming it says `efs` at registration, which a control plane older than wire 70 refuses. Then converge each workspace node, draining it as for any change the node reads.

6. **Converge the control plane** with the new configuration, as you converge any change to it, so the controller reads `server.workspaces.homes`.

7. **Run `billet check` on the control plane, and read the homes lines.** It proves the file system as every start will: encrypted, its policy billet's, every access point on it a forced-uid home of this deployment, an available mount target, and a credential minted from the client role. It then reads what each node that runs workspaces last answered when the control plane asked it to reach every mount target through its own tunnel (#1184): every target reached over TLS, of this file system, within the last 30 minutes. Passing, it says:

   ```text
   homes    efs fs-0123456789abcdef0 in us-west-2, owners' uids from 1000000000 to 1999999999
            policy denies 5 ways in and allows nothing
            mount targets 10.0.1.25
            0 access points of EFS's 10000 a file system
            mints from arn:aws:iam::123456789012:role/acme-ci-homes-client, one access point a credential
            node ws-1 reached 10.0.1.25 over TLS, 2m14s ago
   ```

   Anything else about the file system is a refusal naming what is wrong, and every workspace start waits until it is right rather than starting without a home. A node's tunnel is reported by `billet check`, never refused, and holds no start: it is the fleet's state, which only the running controller asks again, and refusing it would refuse the converge that upgrades the control plane before its nodes. A node that has not answered since it last registered, answered more than 30 minutes ago, speaks a wire older than the probe's, did not reach a mount target, or was not asked a mount target EFS lists now is listed: under `NOT REACHED` a mount target the node did not reach, with what could not be done (no TCP connection, a TLS handshake that failed, the NFS call refused, or no answer in time), and under `UNCHECKED` a node whose tunnel could not be told. Read those lines: a check that passes with either has not shown that node reaching the homes. The control plane's metrics carry the same judgement as `billet_efs_home_tunnel{node,state}` ([Metrics](../operating/metrics.md)), so an alert on its `not_reached` or `unchecked` says so without anyone running the check. With no node running workspaces yet, it says so; run it again once they have registered, which is when each is first asked.

   **What a node's probe proves.** The control plane makes billet's own check access point (an empty directory at `/homes/.check`, forcing `2000000000`, a uid no owner is ever given) and asks each node to reach every mount target through its tunnel under a credential that may mount it and write nothing, with one NFS NULL call over the tunnel's TLS. That proves the node reaches the mount targets, that their TLS ends at Amazon under the file system's name, and that the tunnel's handshake is taken. NFS answers NULL before it authorises anything, so a reached target does not by itself prove the credential would be refused elsewhere: that is measured from a host in the [credential homes record](../reference/records/credential-homes.md) (2026-12-02), and a real guest's mount there too ([#1262](https://github.com/billet-dev/billet/issues/1262), 2026-12-04).

A workspace is then placed only on a node that says, at registration, that it attaches EFS homes, and a start is never sent without its owner's home. The control plane renews each running workspace's credential every half hour, and again at once when its node registers as a new process, which is how a node restarted under a running workspace makes its tunnel again: the guest's mount is hard, so it waits for the tunnel rather than failing the agent's writes. A guest whose golden was built from a guest image that predates EFS homes refuses its home, and its start names the golden to build again.

## Removing it

An owner's home outlives the stack: the file system and its policy carry `prevent_destroy`, so Terraform refuses to turn `enable_homes` off while it manages them, and the backup vault cannot be deleted while it holds recovery points. To stop using the homes, in this order, naming the control plane's own configuration (`--config /etc/billet/billet.yaml` on a packaged controller) on every billet command, so each acts on that controller's ledger:

1. **Seal admission** with `billet drain --config /etc/billet/billet.yaml` (without `--wait`), so no workspace is created or resumed while the homes are taken away; a suspend still runs. Note whether it says it sealed admission or found it already sealed: only a seal this procedure made is this procedure's to lift.
2. **Let what was admitted before the seal settle**: a workspace still creating or resuming may already be running with its home mounted, and is suspended only once it is running. Wait until `billet workspaces show` reports none creating or resuming.
3. **Suspend every running workspace**, while the control plane still renews their homes' credentials, and confirm each one suspended (`billet workspaces suspend`, then `billet workspaces show`): a control plane with no EFS homes renews none, and a running workspace would lose its home within the hour. A Firecracker node suspends no workspace yet ([#514](https://github.com/billet-dev/billet/issues/514)), so there each running workspace is removed instead, which keeps its owner's home on the file system and its conversation there, and discards its disks.
4. **Move `server.workspaces.homes` off `efs`** and converge the control plane; if the fleet's node policy is an `iam_policy_json` override pasted from `billet init iam`, generate it again from the changed configuration, so it carries no homes grant (with the homes on, generate it with `--without-homes`, since the homes module attaches that grant itself).
5. **Take what the homes keep out of Terraform's state**: the file system, its policy, the vault, and the backup role and its policy, which AWS Backup uses to manage the recovery points the vault keeps (`terraform state rm` on each, under `module.billet.module.homes[0]`). The apply that turns `enable_homes` off then removes the mount targets, the security group, the client role and the control plane's grant, and leaves those in place; read its plan first.
6. **Reopen admission** with `billet resume --config /etc/billet/billet.yaml`, only if step 1 sealed it: a seal that was there before is its owner's.
7. **Remove the file system, its policy, the vault and the backup role yourself** when their homes and recovery points are no longer wanted.
