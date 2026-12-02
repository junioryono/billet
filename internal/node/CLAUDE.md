# internal/node

The node runtime: it turns leases into compute, renews them, serves the caches, and holds custody of what it cannot account for. Load `billet-capacity` before changing anything here, and `billet-storage-and-cache` for the caches.

- Compute billet cannot account for is held in custody and renewed, never resold; it is released only on proof it is gone.
- A cleanup obligation is owed to the compute, not to the lease.
- `Recover` runs at every registration, so what it finds includes this process's own jobs.
- A workspace's VMM is never swept, recovered as an orphan or adopted as a job: `Sweep` and `recoverLeftovers` read the workspace computes the ledger charges this node before destroying anything, and stop on a failed read (`workspaces.go`).
- An orphan is destroyed only once the control plane accepted the list it is in: the sweep and the recovery report what the provider lists (`reportInventory`) before destroying, the plane refuses a list naming a lease or a workspace compute the ledger charges to another node (`alloc.CheckInventoryPlacement`), and a refused or unanswered list holds every orphan, counted in the sweep's result, until a later sweep is accepted; a recovery refused that way adopts only what the ledger charges this node, destroys nothing and fails (#1081).
- A drain waits for compute, not for entries: a running entry whose instance is proved ended stops counting.
- An adopted job goes on being measured, and the custody that ends it reports its usage before the lease is released; a handoff keeps what was measured for the next process (#384).
- Non-test files in this package and `internal/nodeclient` directly import neither `server`, `state` nor `nodeplane`, nor any package below them (the depguard rule `noderuntime`): the dispatch vocabulary comes from `internal/dispatch`, a lease's words from `internal/lease`. Tests are exempt and may stand a real plane up. `alloc` is still imported, for the in-process mode, and through it the node still reaches the ledger.

Gates (CI runs them on every push; locally, `scripts/gates/verify.sh`): `scripts/gates/check.sh`.
