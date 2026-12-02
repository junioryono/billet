# Workspaces

A workspace is a long-lived microVM for one task: an ordinary git checkout on a fresh branch, the application's whole stack running, restored from a warm golden snapshot rather than booted ([ADR-017](../reference/decisions/adr-017-workspaces.md)). It is a resource of its own, not a job with a longer lease: it is never advertised to GitHub and never charged to a tier, and it lives until an explicit request removes it.

Firecracker runs workspaces ([#976](https://github.com/billet-dev/billet/issues/976)): a workspace is restored from its golden into a network namespace of its own, with its checkout on a volume of its own, and every fork is proved unique before it is released ([#938](https://github.com/billet-dev/billet/issues/938)), its network held inside its namespace until then ([#1070](https://github.com/billet-dev/billet/issues/1070)). Each destroy is settled only on a proof that its VMM and its checkout are gone, or on your acknowledgement that its store is lost ([#1085](https://github.com/billet-dev/billet/issues/1085)), and a deployment turns workspaces on with the block below. A workspace will be placed only on a node whose billet speaks wire 65, which proves its forks, holds their network until then, keeps each checkout to the store the ledger names and takes the workspace's repository token, so upgrade the nodes first. No delivery kind is defined yet, so a workspace is given no credential home, model credential or secret. A workspace has no repository token until [#1001](https://github.com/billet-dev/billet/issues/1001) lands, and its git credential helper answers that it has none.

```yaml
server:
  workspaces:
    idle_warning: 4h
    max_per_owner: 5
    golden_images: [acme-web@verified]
    max_vcpu: 8
    max_memory: 16GiB
    network:
      egress:
        allow: [registry.npmjs.org, "*.pypi.org"]
      preview_ports: [3000]
```

Absent, the control plane runs no workspace and refuses every request for one. The keys are in the [configuration reference](../reference/configuration.md).

## What holds capacity, and when it comes back

Every VMM a workspace runs, and every VMM a golden is built in, is a compute lease of its own, charged to its host from the moment it is placed. Placement uses the same measurement a tier's escrow spends, every tier's unmet floor held back first, so a workspace and a tier can never be sold the same room. `billet status` says how many are open in each state and what each host is charged for them, and the decommission check, a placement change's check and the pool's idleness and release proofs all count them.

A compute lease has no TTL. Silence from a host proves nothing about a VMM there, so the reaper never touches one. Its charge ends only on a proof:
- the backend's synchronous confirmation that the VMM is gone (`teardown_stopped`);
- the host positively finding no instance for it, twice, at least two minutes apart (`inventory_absent`): a host that restarted under a workspace, whose workspace then needs recovery rather than reading as running. Asking touches nothing, and an answer that is not a positive finding starts the count again;
- an operator's assertion for a host the operator has decommissioned (`operator_forced`, `billet workspaces force-gone`), the one case a proof never arrives for. A decommission does not wait on workspace computes, which stay charged until then; a host merely out of contact is asked again when it returns.

A launch whose answer was lost stays charged, and the controller asks again; a destroy the backend only accepted stays charged, and it is asked again until a later answer proves the VMM gone.

## Only an explicit request stops one

Suspend, resume and destroy are requests that name the workspace, made by its owner or an operator, recorded in the ledger and carried out by the controller:

```bash
billet workspaces                                 # every open workspace
billet workspaces show <workspace>                # its compute leases and generations
billet workspaces suspend <workspace> --by alice
billet workspaces resume <workspace> --by alice
billet workspaces destroy <workspace> --by alice
```

Idle time produces a warning and a suspension recommendation, once per idle spell. What billet sees of a workspace being used is, for now, its start or resume and every request that names it; the guest's own activity (an attach, a preview, the agent) reaches the control plane with [#511](https://github.com/billet-dev/billet/issues/511) and [#517](https://github.com/billet-dev/billet/issues/517), and until then a workspace in steady use is warned once per `idle_warning` since its last start or request. The warning is recorded on the workspace (`IDLE WARNED` in the listing) and sent to every `server.alerts` destination as a `workspace-idle` notice. Nothing is stopped.

A suspension writes one generation (the VM's memory and state, and snapshots of its system disk and its checkout volume), records it durably, and only then stops the VMM, keeping both disks. The generation may run only once its source VMM is proved gone, and it runs at most once: a resume claims it in the ledger before anything is loaded, a claim is never undone, and a resume is never sent twice. One whose answer was lost asks only whether its VMM runs: if it does, the resume ran; if not, the workspace needs recovery, never running. A resume nothing acted on (a host draining, or a command the plane never delivered) keeps its generation and is asked again, and a resume is placed only on the host holding the generation while that host still has its provider, store and fingerprint.

A fork is a new workspace for the same owner, restored from the source's golden, with the files of an immutable view of the source's checkout copied in and a fresh branch (`billet/<name>` unless one is named). The source keeps running.

## Your own workspaces: `billet ws`

A workspace's owner reaches it from their own terminal with `billet ws`, and from their agent's tools through the edge's MCP endpoint ([ADR-041](../reference/decisions/adr-041-workspaces-for-their-owners.md)). Both need the edge with `server.edge.tokens` ([Tokens for programs, and MCP](edge.md#tokens-for-programs-and-mcp)), and act for a person signed in with GitHub, on that person's workspaces alone:

```bash
billet ws login --server https://billet.example.com           # a browser on this machine approves it
billet ws login --server https://billet.example.com --device  # or a code entered in a browser anywhere
billet ws new --repository acme/web --name fix-login --wait   # from acme/web's newest golden
billet ws ls
billet ws fork <workspace> --name fix-login-2
billet ws suspend <workspace>
billet ws resume <workspace>
billet ws rm <workspace> --wait                               # refused while its checkout holds unsaved work
billet ws rm <workspace> --discard --wait                     # removes it whatever its checkout holds
billet ws attach <workspace>                                  # once the edge's relay serves it (#511)
billet ws logout
```

A workspace is its owner's by GitHub's id for them, so another person's is answered as one that does not exist, and so is one created before owners' ids were recorded, which only an operator reaches. A create, a fork and a resume are each checked with GitHub, through the repository's workspaces App, that the owner may still write to the repository; a suspend and a removal are not, so an owner who lost access, or a GitHub that does not answer, never keeps anybody from stopping their own workspace. A removal is refused while the workspace's checkout holds changes not committed or commits not on the remote, naming them as its guest reports them (the guest's claim, bounded and quoted), and while what it holds cannot be read, since a removed workspace's disks are gone and only its conversation survives; `--discard` (MCP's `discard`) removes it anyway, and a suspend keeps everything. Nothing yet asks a workspace's guest what its checkout holds (the guest's side is [#976](https://github.com/billet-dev/billet/issues/976)'s, its relay [#511](https://github.com/billet-dev/billet/issues/511)'s), so until it does (the control plane's question is [#1039](https://github.com/billet-dev/billet/issues/1039)) every removal without `--discard` is refused as could-not-tell. A request asked again while the workspace carries it out is the one already asked; asked of a workspace that needs recovery, which only a removal ends, it is refused. An MCP client has the same seven operations as tools: `list_workspaces`, `get_workspace`, `create_workspace`, `fork_workspace`, `suspend_workspace`, `resume_workspace` and `remove_workspace`.

## Goldens

A golden is built from one of `golden_images`, captured once its builder runs, and recorded in the ledger with the evidence its builder's node reported: the digests of its memory, VM state and published record, its system disk, the host's compatibility fingerprint, the deployment and its scope (the repository). The evidence is accepted only from the node process that took the build, and every restore carries it back for the node to compare before anything is loaded. A golden is published once its builder is proved gone, and restored only on a host of the same store whose fingerprint is identical; until its share through the store succeeds (asked again every pass), only a host holding a copy restores it.

```bash
billet workspaces goldens
billet workspaces goldens build --scope acme/web --image acme-web@verified --vcpu 4 --memory 8GiB --by alice
billet workspaces goldens retire <golden>
```

A retired golden is removed once nothing restored from it is still charged: each host's copy, then its family in the store. A sweep removes golden families from a store only when this deployment's ledger names no builder of theirs, and reports, without touching, a family another deployment owns or whose owner cannot be read.

## Drains, upgrades and restarts

A node process that restarts, an upgrade's included, leaves its workspaces running and recovers none of them as orphans or jobs. What needs a host empty waits on, or refuses over, the workspaces it holds, because only an explicit request ends one: a compute barrier (`billet drain --wait`) sees their VMMs in the host's inventory, and a decommission and a pool release count their compute leases.

Never downgrade a node below protocol 52 while it holds a workspace: an older binary has no notion of one, and its sweep would destroy the VMM as an orphan.

Never rename a node while it holds anything. The ledger charges a workspace's VMM, and a job, to the node name it was started under, so the same machine registering under another name (`node.name` changed, or a loopback node whose default name follows a hostname that changed) would see that compute as its own orphans. Since [#1081](https://github.com/billet-dev/billet/issues/1081) it cannot end any of it: the control plane refuses a registration whose list names compute another node name holds, a node destroys an orphan only once the control plane has accepted the list it is in, and a Firecracker node that has run under a name the control plane accepted refuses to start under a new one while its `chroot_base` holds a microVM of its deployment. Each refusal names the old name: set `node.name` back to it, and rename the host only once what it ran there has ended.

## Firecracker

Firecracker builds, captures and shares goldens (#508) and launches and destroys workspaces from them ([#976](https://github.com/billet-dev/billet/issues/976)):
- **The launch.** A workspace is a restore of its golden into a network namespace of its own ([#510](https://github.com/billet-dev/billet/issues/510)), its egress the list recorded on the workspace and its preview ports the only way in. A node runs one only when it has `node.firecracker.workspace_network`, its egress host, its routes and the host's rules around workspaces proved, a root disk that restores goldens and one that keeps checkout volumes; anything missing refuses the launch.
- **The checkout.** It is a volume of its own, `workspace-<id>` in the site's Ceph cache pool, created on the workspace's first VMM at `node.firecracker.workspace_volume` (32 GiB by default; RBD allocates only what is written). The node attaches it after the restore by replacing cache slot 0, which every golden leaves empty, and only then tells the guest its size. The guest's agent waits for that and for `/dev/vdb` to have exactly that size, formats it only when it is proved blank (no filesystem a probe names, and its first MiB reads back as zeros, so a failed read never formats a checkout), and mounts it at `/work/<owner>/<name>`: one path per repository, the same in every workspace of it and never one naming the workspace, so the agent's conversations and memory, which it keeps by working directory, build up across a repository's workspaces (#517). The host names that path, and the guest mounts nothing at any other. A volume another host still has open is refused rather than mapped twice, and a fork whose checkout cannot be attached is ended rather than run without it.
- **The destroy.** A destroy lets go of the checkout's mapping once the VMM is proved gone, keeping the volume, and releases the workspace's capacity only on that proof. The volume is removed through the store's trash once the workspace is destroyed, by a host of the store it was made in, which the discard names: a host now on another store refuses it rather than answer the volume gone from its own pool. While any host not decommissioned is on the store (registers it, or ran a workspace's VMM there), that host discards. Once none is, a workspace none of whose starts was ever handed to a host had no checkout and is destroyed without a discard, and one whose store is gone for good waits for its discard until you record that loss with `billet workspaces forget-store <store> --by NAME --reason "..."` (the store as `billet workspaces show` names it beside each compute), refused while any host not decommissioned is on the store; its destroy then ends without the discard and it is shown as `store_lost`, never destroyed, and a host registering the store again ends your acknowledgement, so it never settles a checkout made there since. `billet workspaces show` and the API say what each destroyed workspace's storage was settled on ([#1085](https://github.com/billet-dev/billet/issues/1085)). A mapping is judged by the image's id, never its name alone, since the kernel keeps the name an image was mapped under through a rename: if a mapped checkout was renamed by hand and a new image created under its name, the destroy refuses, naming the device and the image id it maps, and holds the compute until an operator has unmapped that device (`rbd device unmap /dev/rbd<N>`) after checking nothing uses it.
- **What a workspace is given.** Credentials and secrets reach a workspace's guest only at one stage of its agent, after its fork is released and before its checkout or anything of the workspace runs, behind the barrier that makes a fork unique before it is released ([#938](https://github.com/billet-dev/billet/issues/938), built). Each kind of delivery is defined by its own issue, and delivered only to a fork recorded proved unique and released; the plane, a node and the guest each refuse a kind they do not define. The repository token ([#1001](https://github.com/billet-dev/billet/issues/1001), [The workspaces App](workspaces-app.md#what-a-token-reaches)) reaches the guest with its start and is renewed before it expires, so a workspace pushes to its repository; a workspace's secrets ([#1008](https://github.com/billet-dev/billet/issues/1008)) and its owner's home (below) reach the guest's root receiver over vsock, never its metadata.
- **The owner's home ([#513](https://github.com/billet-dev/billet/issues/513)).** Where `server.workspaces.homes.backend` is `cephfs`, every workspace starts with its owner's credential home, a CephFS subvolume per owner on the volume each workspace node's `node.ceph.homes` names. The node provisions it for each start with a key of its own for that compute alone, proved confined to the owner's subvolume, and adds the cluster's public network to the guest's egress, by the mark the host's guard admits. The guest's receiver mounts it at `/var/lib/billet/home` with its own kernel client, over msgr2's secure mode, before the guest is told its checkout; the coding agents keep their whole configuration there, `claude/` and `codex/`, each the runner account's and 0700. A workspace never starts without its home. An owner whose GitHub ids were never recorded is refused, a node that does not provision homes runs no workspace, a golden built from a guest image older than this billet is refused with its name (build it again), and a home not mounted holds the start and asks again; a home the cluster did not answer for is asked again too, never refused, so a moment's outage ends no new workspace. Before it gives a compute anything, the node records which home, on which backend and where, in `<node.state_dir>/homes/`, and a destroy revokes what that record names once the VMM is proved gone, and answers only then, whatever the destroy carries: turning homes off leaves no key behind. A start that fails after its key was made, and leaves no VMM, revokes it before it is answered. A node whose `node.ceph.homes` moved to another cluster, volume or group, or was removed, while a record names the old one cannot tell whether that key is revoked, and its destroy fails until the block is put back. Upgrade the control plane before turning on `node.ceph.homes` on a node: the node's registration then names its home backend, which an older control plane refuses. The home is the owner's laptop `~/.claude` in risk too: every workspace of the owner can read and write it, so a dependency in any of their repositories can read their conversations and their login.
- **The coding agent ([#1151](https://github.com/billet-dev/billet/issues/1151)).** Where the deployment accepts the `claude-code` component (`images.accept`, [Components the image leaves out](guest-images.md#components-the-image-leaves-out)), the agent starts last in a workspace's start, from a unit of its own (`billet-guest-coding-agent.service`, which keeps its tmux server running once the start returns), in tmux session `billet-agent` on a server of its own as the runner account, in the checkout, as `claude --remote-control <workspace name>`, so it appears under the workspace's name in its owner's claude.ai/code list and the Claude app. It starts on a new conversation, or `--resume <id>` where the start names one, never `--continue`, with umask 077, its updater off, the workspace's secrets in its environment (an owner's `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`, `OPENAI_API_KEY` for Codex; a secret never sets `CLAUDE_CONFIG_DIR`, `CODEX_HOME` or anything else the start sets itself), and `CLAUDE_CONFIG_DIR` and `CODEX_HOME` in the owner's home. Remote Control needs a claude.ai sign-in: the owner makes it once with `/login`, attached to the session (`tmux -S /run/billet/agent/tmux.sock attach -t billet-agent` in the workspace's terminal), and every workspace with that home is signed in. Its hooks record whether it is working, waiting for the person, or finished in `/run/billet/agent/state.json`, the runner account's alone, the guest's word, which decides nothing. An image without the component, a workspace whose home is not mounted, and a start naming no workspace start no agent and say so in the guest's journal.
- **A start that left no VMM.** A failed start that the node proves left no instance is answered by the checkout: if no guest was ever told it, the workspace is destroyed as one that never ran; if one may have been, its compute is recorded gone and the workspace waits in `needs_recovery`, its checkout kept, for a person to decide; if the node cannot tell, the start is asked again.
- **Not yet built:** suspending and resuming are [#514](https://github.com/billet-dev/billet/issues/514), and views and the fork's copy are [#515](https://github.com/billet-dev/billet/issues/515); a Firecracker node refuses each.
