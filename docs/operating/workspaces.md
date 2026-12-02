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

A workspace is its owner's by GitHub's id for them, so another person's is answered as one that does not exist, and so is one created before owners' ids were recorded, which only an operator reaches. A create, a fork and a resume are each checked with GitHub, through the repository's workspaces App, that the owner may still write to the repository; a suspend and a removal are not, so an owner who lost access, or a GitHub that does not answer, never keeps anybody from stopping their own workspace. A removal is refused while the workspace's checkout holds changes not committed or commits not on the remote, naming them as its guest reports them (the guest's claim, bounded and quoted), and while what it holds cannot be read, since a removed workspace's disks are gone and only its conversation survives; `--discard` (MCP's `discard`) removes it anyway, and a suspend keeps everything. The control plane asks the workspace's guest through its node, over the relay its terminal uses, what its checkout holds ([#1039](https://github.com/billet-dev/billet/issues/1039)): the guest's checkout service runs git as the checkout's owner, never as root, with nothing the repository configures run, and judges "not on the remote" against the checkout's own remote-tracking refs as they last were, with nothing fetched, so a commit pushed from somewhere else and never fetched here still refuses, and a remote-tracking ref left behind by a branch deleted on the remote still counts as the remote. Only a remote fetched from and pushed to over a network is a remote (`https`, `http`, `ssh`, `git` or scp-style, to a host other than the guest itself): a commit only on a remote that is a path in the guest, on `localhost`, a loopback or unspecified address in any form, an address with a zone, an authority holding `?` or `#`, the guest's own name or systemd-resolved's names for itself, a name its hosts file maps to itself, or one of its own addresses, reached through a remote helper, or pushed through a push URL that is any of those, is nowhere else. A stash and a commit only a tag holds are unpushed; files git ignores are not counted. Repositories in the checkout's own directories, one level down, are read as the checkout is, each name prefixed with its directory. A workspace that is not running, a guest with no checkout service (a golden built from an image older than the service; rebuild it), a node whose billet is older than wire 69, a repository holding submodules or keeping a removed one's repository under `.git/modules`, a repository with linked worktrees (`.git/worktrees`), one whose index hides files from git (skip-worktree or assume-unchanged), a checkout whose `.git` is a file rather than a directory, a repository that shares another's (`commondir`) or whose configuration file is linked elsewhere, one whose configuration (its own, its owner's `~/.gitconfig` or the system's) includes another file, rewrites a URL (`insteadOf`), chooses how ssh or its transport is run or where HTTP connects (`core.sshCommand`, `core.gitProxy`, `http.curloptResolve`, a proxy in `http.proxy`, `http.<url>.proxy` or `remote.<name>.proxy`) or places its work tree (`core.worktree`, `core.bare`), a checkout whose owner's account or home cannot be found, one with a remote whose name has a slash, whose fetch writes into another remote's tracking refs, or that is named in `.git/remotes` or `.git/branches`, and a git that wrote any diagnostic are each could-not-tell. Any other host name is judged by its spelling, never resolved: the guest's resolver is the guest's. A change git is configured to overlook (`core.fileMode`, `core.ignoreCase`, `core.trustctime`, `core.checkStat`, `core.symlinks`) is still a change. A removal the read allows is carried out only once the guest, its checkout frozen so nothing more is written, reports it saved again, and the VM is paused while the freeze holds and stopped paused (the freeze lasts at most 20 seconds, and is let go the moment the node does, or, by a checkout service killed while it held one, at its restart and no sooner than those 20 seconds; a pause that came too late or found the freeze let go resumes the VM and refuses the removal); a write between the two refuses the removal then, the workspace runs on, and `billet ws show` says why. A request asked again while the workspace carries it out is the one already asked; asked of a workspace that needs recovery, which only a removal ends, it is refused. An MCP client has the same seven operations as tools: `list_workspaces`, `get_workspace`, `create_workspace`, `fork_workspace`, `suspend_workspace`, `resume_workspace` and `remove_workspace`.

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
- **What a workspace is given.** Credentials and secrets reach a workspace's guest only at one stage of its agent, after its fork is released and before its checkout or anything of the workspace runs, behind the barrier that makes a fork unique before it is released ([#938](https://github.com/billet-dev/billet/issues/938), built). Each kind of delivery is defined by its own issue, and delivered only to a fork recorded proved unique and released; the plane, a node and the guest each refuse a kind they do not define. The repository token is the one kind defined ([#1001](https://github.com/billet-dev/billet/issues/1001), [The workspaces App](workspaces-app.md#what-a-token-reaches)): it reaches the guest with its start and is renewed before it expires, so a workspace pushes to its repository. A workspace has no credential home, model credential or secret yet.
- **A start that left no VMM.** A failed start that the node proves left no instance is answered by the checkout: if no guest was ever told it, the workspace is destroyed as one that never ran; if one may have been, its compute is recorded gone and the workspace waits in `needs_recovery`, its checkout kept, for a person to decide; if the node cannot tell, the start is asked again.
- **Not yet built:** suspending and resuming are [#514](https://github.com/billet-dev/billet/issues/514), and views and the fork's copy are [#515](https://github.com/billet-dev/billet/issues/515); a Firecracker node refuses each.
