# Workspaces

A workspace is a long-lived microVM for one task: an ordinary git checkout on a fresh branch, the application's whole stack running, restored from a warm golden snapshot rather than booted ([ADR-017](../reference/decisions/adr-017-workspaces.md)). It is a resource of its own, not a job with a longer lease: it is never advertised to GitHub and never charged to a tier, and it lives until an explicit request removes it.

```yaml
server:
  workspaces:
    idle_warning: 4h
    max_per_owner: 5
    golden_images: [acme-web@verified]
    max_vcpu: 8
    max_memory: 16GiB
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

Idle time produces a warning and a suspension recommendation, once per idle spell. What billet sees of a workspace being used is, for now, its start or resume and every request that names it; the guest's own activity (an attach, a preview, the agent) reaches the control plane with [#511](https://github.com/junioryono/billet/issues/511) and [#517](https://github.com/junioryono/billet/issues/517), and until then a workspace in steady use is warned once per `idle_warning` since its last start or request. The warning is recorded on the workspace (`IDLE WARNED` in the listing) and sent to every `server.alerts` destination as a `workspace-idle` notice. Nothing is stopped.

A suspension writes one generation (the VM's memory and state, and snapshots of its system disk and its checkout volume), records it durably, and only then stops the VMM, keeping both disks. The generation may run only once its source VMM is proved gone, and it runs at most once: a resume claims it in the ledger before anything is loaded, and a claim is never undone, so a lost answer or a restart never loads it twice. A resume whose VMM ended before it was proved running leaves the workspace needing recovery, never running.

A fork is a new workspace for the same owner, restored from the source's golden, with the files of an immutable view of the source's checkout copied in and a fresh branch (`billet/<name>` unless one is named). The source keeps running.

## Goldens

A golden is built from one of `golden_images`, captured once its builder runs, and recorded in the ledger with the evidence its builder's node reported: the digests of its memory, VM state and published record, its system disk, the host's compatibility fingerprint, the deployment and its scope (the repository). The evidence is accepted only from the node process that took the build, and every restore carries it back for the node to compare before anything is loaded. A golden is published once its builder is proved gone, and restored only on a host of the same store whose fingerprint is identical.

```bash
billet workspaces goldens
billet workspaces goldens build --scope acme/web --image acme-web@verified --vcpu 4 --memory 8GiB --by alice
billet workspaces goldens retire <golden>
```

A retired golden is removed once nothing restored from it is still charged: each host's copy, then its family in the store. A sweep removes golden families from a store only when this deployment's ledger names no builder of theirs, and reports, without touching, a family another deployment owns or whose owner cannot be read.

## Drains, upgrades and restarts

A node process that restarts, an upgrade's included, leaves its workspaces running and recovers none of them as orphans or jobs. What needs a host empty waits on, or refuses over, the workspaces it holds, because only an explicit request ends one: a compute barrier (`billet drain --wait`) sees their VMMs in the host's inventory, and a decommission and a pool release count their compute leases.

Never downgrade a node below protocol 51 while it holds a workspace: an older binary has no notion of one, and its sweep would destroy the VMM as an orphan.

## Firecracker

Firecracker is the one backend that runs workspaces. A Firecracker host reports that it runs none until its network namespace ([#510](https://github.com/junioryono/billet/issues/510)) and restore barrier ([#938](https://github.com/junioryono/billet/issues/938)) exist: ADR-017 refuses a workspace without the enforcement they provide. It still builds and captures goldens.
