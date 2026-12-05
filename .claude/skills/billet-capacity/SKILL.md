---
name: billet-capacity
description: "Load when touching internal/alloc, internal/server/listener*.go, internal/nodeplane, internal/node or internal/nodeclient/loop.go; when changing what a tier advertises; when adding a lease phase, a placement rule or a teardown path; and when a bug looks like double-booked capacity, a job that never launched, capacity that never came back, or a container nobody destroyed."
---

# Capacity, leases and custody

## What this area is

`internal/alloc` is the allocator: the capacity ledger, the lease state machine (`validTransitions`), placement, floors, the compute barrier, quarantine, force operations, enrollment and revocation records. `internal/server` runs one listener per tier against GitHub's scale-set API and consumes escrow; `internal/nodeplane` dispatches commands to hosts over the wire and `internal/node` executes them, holding custody of what it cannot account for. The one sentence everything below serves: billet must never promise a machine it does not have, and capacity is handed back only on proof that the compute is gone.

Each invariant below is one line here and stated in full, with the incident or measurement behind it, in the reference file its group names. Read the reference before changing anything the invariant covers.

## Invariants

### Buying capacity: [references/admission.md](references/admission.md)

- **Capacity is bought when a runner starts, and it is a vector.**
- **A guarded host is also held to the memory it reports, where the fleet is measured (#754).**
- **Nothing is reserved for an idle tier, and there is no rotation (#140).**
- **A target's share is a narrower deployment ceiling (#192).**
- **A target's weight ranks who buys next while targets contend, and decides nothing else (#530).**
- **`hold` holds one host for a shape that fits nowhere, and a waiter holds back only what could keep it waiting (#527).**
- **Status separates ownership from phase.**
- **A commitment made to a remote service cannot be revoked by a local timer.**
- **An assignment billet cannot back yet is kept, and bought for ahead of the order before GitHub's pickup deadline (#950, ADR-048).**
- **A pool member GitHub cannot route work to is retired on GitHub's per-registration word, never on the aggregate.**
- **A runtime prediction may choose a host and decides nothing else (#524).**
- **A tier naming an architecture is placed only on nodes that reported it, and a node that reported none serves only tiers naming none (ADR-022).**
- **The loop that decides never waits for a machine to start (#708).**

### Leases: [references/leases.md](references/leases.md)

- **The lease state machine is written down and terminal phases have no successors.**
- **A remote lease is charged for the shape, not the tier request.**
- **The epoch is a fence and a reclaim bumps it.**
- **A heartbeat pass's budget starts after it holds the mutex.**
- **Exactly one party renews a lease, and every defect here was a moment when that count was zero.**
- **An inventory that shrinks is capacity that gets resold.**
- **billet attributes a lost job, and re-runs one only for a tier that asks and only on GitHub's proof of a lost runner.**
- **A job GitHub stopped offering is found on GitHub's word and billet's own record, never on a timer alone, and decided once (#911).**
- **A stranded job is recovered only for a tier that asks, by a cancel that ends nothing running and a re-run sent only once that very attempt is over, once per run, with the ledger between the two.**
- **A reserved fleet's claim is released by a proof.**

### Custody, quarantine, drains and sessions: [references/custody-and-drains.md](references/custody-and-drains.md)

- **A hold delays a destroy a completion already asked for, and never authorises one; a pool member's retirement asks about it too.**
- **Compute billet cannot account for is a named state, never resold.**
- **`Recover` runs at every registration, not only at start, so what it finds includes this process's own jobs (#227).**
- **A drain waits for compute, not for entries.**
- **Quarantine holds capacity for compute nobody has accounted for.**
- **Time warns; it does not authorise a teardown.**
- **A listener's drain does not wait for an anonymous pool slot that never started a job (#220).**
- **A drain is two barriers, and the second asks the machines.**
- **A drain trusts a tier's count of assigned work only from an empty withdrawn poll after the seal and after the tier's last lease closed (#140).**
- **An unsealed server stop is a handoff, not a drain (#365, #368).**
- **A node hands over on a stop only when its config says so (#374).**
- **A launch that has begun is finished, not cancelled, by a stop (#393).**
- **A job's measurement follows it into custody and across a handover (#384).**
- **A superseded process says what it holds to whichever controller serves, and takes nothing another was given (#685).**
- **A clean exit withdraws; silence still means nothing.**
- **A restart waits for its own message session, and so does a failover.**
- **A tier whose session fails keeps everything it holds while it reopens (#207).**

### The pool of rented bare metal: [references/pool.md](references/pool.md)

- **A pool order is committed before its source is asked, and read back before anything else is done about it (ADR-030).**
- **A lost answer is sent again only inside the source's deduplication window; past it, the order is uncertain and a person decides.**
- **Nothing is ordered on an architecture while an order there is unknown, and demand grows the pool one host at a time while any placed host has not joined.**
- **An order records its source's scope and is read back only there; a resend the source refuses is uncertain, not refused.**
- **A pool host joins on its source's word only when every check vouches for its key; a contradiction holds its order, and could-not-tell waits for a person (ADR-030).**
- **Only a whole console line names a key, and nothing a pool host's join prints can be one.**
- **A pool host is released only on proof, sealed in the transaction that reads it, with its node's certificates revoked first (ADR-030).**
- **The pool shrinks only by drain: idle_after proposes a release, read again in its own transaction, and only the proof releases.**

### Workspaces and goldens: [references/workspaces.md](references/workspaces.md)

- **A workspace is a resource of its own, and its VMMs are a compute lease kind of their own, in `workspace_computes`, never rows in `leases` (ADR-017, #509).**
- **Every capacity sum and every count of what holds a host reads workspace computes beside leases, and a structural test refuses one that does not.**
- **A workspace compute has no TTL and leaves its charge only on a proof: the backend's confirmation, the host's positive absence twice across a grace, or an operator's assertion for a decommissioned host.**
- **A node never sweeps, recovers as an orphan or adopts as a job an instance whose id is a workspace compute, and stops with nothing destroyed when it cannot tell which those are.**
- **A node destroys an orphan only once its plane accepted the list it is in, and the plane refuses a list naming a lease or a workspace compute the ledger charges to another node (#1081).**
- **Only an explicit request suspends, resumes or destroys a workspace; idle time warns once and stops nothing.**
- **A workspace is created or forked only after its owner is proved able to write, by GitHub's ids, which the row records (#512).**
- **A generation is eligible only once its source is proved gone, and runs at most once: a claim is never undone.**
- **A golden's evidence is accepted only from the node process that took its build, and it is published only once its builder is proved gone.**
- **A golden's declaration is read at its ref and held to every rule before anything is recorded, and an application golden is never built or published of its image alone (#518).**
- **A workspace is its owner's by GitHub's id, and what grants new access is proved again (#517, ADR-041).**
- **A workspace's network is recorded on it, within the configured one, and no VMM of it starts without it (#976).**
- **A failed workspace start is answered nothing started only on the checkout's proof that no guest was ever given it (#976).**
- **An application's browser session is a workspace compute of kind `browser_session`, admitted against its application's quotas in the transaction that records it, and ended only by its compute's proof; time only asks (#1022).**
- **A browser context's one writer is its open persisting session, decided where a session is recorded; its save settles before its VMM is stopped, within its bound, and only a verified read-back makes a version READY (#1023).**
- **A create's clone is recorded pending, asked of its first VMM's host, and settled once on the guest's word, which decides nothing (#1150).**
- **A workspace's VMM is started with its repository token, given the next before the last expires, and loses it on GitHub's refusal or as soon as it is not its running workspace's current VMM (#1001).**
- **A workspace's CephFS home key is owed its revocation from before it is made, and the control plane revokes it on its compute's proof alone, whatever its node did (#1214, #1215).**
- **A workspace's agent starts on a conversation billet chose, one open workspace of its owner's holds it, and a resume is the owner's own, in its own repository and home, on its newest holder's branch (#1037).**
- **A workspace's VMM with a home is stopped only after its guest is asked to settle the home, and a stop left unsettled is recorded and refuses a resume (#1316).**
- **A workspace's agent's state is its guest's word, read on demand, unknown when unread, and decides nothing but its own scheduled run's end (#1324).**
- **A context's keep-alive slot fires once, inside the deployment's window counted where its session is recorded, and its session saves only a proved sign-in (#1032, ADR-054).**
- **A schedule's slot fires once, and an ended run's stop stays open until its workspace proves it moot (#1321, ADR-052).**
- **A removal its owner asked without discard is carried out only by its node, once the guest, its checkout frozen, reports it saved, with the VMM paused while the freeze holds and stopped paused; anything else refuses it and the workspace runs on (#1039).**

Measured facts for this area, dated: [references/measured-facts.md](references/measured-facts.md).

## Checklists

**Adding a lease phase or a transition.** Change `validTransitions` and its table tests together; a terminal phase has no successor, and `requiresPlacement` decides which phases need a bound placement.

**Adding a teardown path.** Only proof the compute is gone releases capacity; a timer never authorises a teardown, and `TestOnlyTheForceOperationDestroysRunningWork` holds who may destroy running work.

**Changing a purchase.** Every purchase goes through `Allocator.Escrow`, whose headroom check and insert are one transaction, and asks the admission queue (`mayBuy`); `TestConcurrentReservationsNeverOvercommit` is the guard. The one purchase that is not an escrow is a remote fallback's growth: `Allocator.ResizeLeaving`, its own transaction, asked through `Server.ResizeAdmission` (#172).

## Where the tests are

- `internal/alloc`: `TestConcurrentReservationsNeverOvercommit`, the barrier tests in `barrier_test.go`, the transition table tests, `TestTheForceDestroyStatementIsWhatTheGoSliceSays`, `TestBothDisruptionStatementsPinTheirWholeStatement`.
- `internal/server`: `heartbeat_budget_test.go`, `sessionrecovery_test.go`, `drain_nondestructive_test.go`, `forcecallers_test.go`, `sessionconflict_test.go`, `stranded_test.go`.
- `internal/e2e`: `computebarrier_test.go`, `holdergone_test.go` (and the live variant), `restart_test.go`, `multiday_test.go`, `wire_test.go`, `stranded_test.go` (a launch no host took, withdrawn on GitHub's cancellation, decided stranded, its run cancelled and re-run once, #911).
- `internal/integration/sessionreplacement_test.go`: `TestLiveSessionReplacement` records the 409 rather than asserting it.

## Related skills

`billet-node-wire` (the transport the commands ride), `billet-lifecycle` (what `local down` does with the barrier), `billet-providers-local` and `billet-providers-aws` (what `List` and `Destroy` prove), `billet-state` (the fence inside every write).
