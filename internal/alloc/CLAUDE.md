# internal/alloc

The capacity allocator: escrow, leases and their state machine, placement, floors, the compute barrier, quarantine, force operations and enrollment records. Load `billet-capacity` and `billet-state` before changing anything here.

- billet never promises a machine it does not have, and hands capacity back only on proof the compute is gone.
- The headroom check and the insert are one transaction; moving the check outside it once produced 28 grants against a ceiling of 4 (`TestConcurrentReservationsNeverOvercommit`).
- `validTransitions` is the lease state machine, and a terminal phase has no successor.
- Every lease write presents its epoch, and a stale one is refused with `ErrFenced`.
- A workspace's VMMs are `workspace_computes`, never leases: every capacity sum and host-holdings count reads both (`TestEveryCapacitySumCountsWorkspaceComputes`), and a workspace compute leaves its charge only on a proof (`MarkComputeGone`); see `billet-capacity`'s workspaces reference.
- This package's SQL lives in `internal/state/queries`, and its production files reach no network, run no subprocess and import no upper layer (`ledgerwriters`, which exempts tests).

Gates (CI runs them on every push; locally, `scripts/gates/verify.sh`): `scripts/gates/check.sh`; `BILLET_TEST_LEDGER=postgres go test ./internal/alloc` with `BILLET_TEST_POSTGRES_DSN` runs the same tests against PostgreSQL. A change to escrow, placement, headroom or renewal runs `scripts/gates/bench.sh` before and after and puts the benchstat comparison in its pull request, run on the shared Linux test host (a laptop's `fsync` hides the commit, which is most of a write on network block storage); ADR-023 sets the fleet those benchmarks are held to, and `docs/reference/records/ledger-write-budget.md` holds what they measured on 2026-10-08 and 2026-10-25.
