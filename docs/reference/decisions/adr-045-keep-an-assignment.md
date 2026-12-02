# ADR-045: Keep an assignment, and buy for it before GitHub's pickup deadline

Accepted, 2026-12-02. Issue #950, building on [ADR-012](adr-012-steady-advertisement.md) (every tier advertises what it could run, and capacity is bought when a runner starts) and the admission order (#157, #527, ADR-027). Built: every direct assignment kept in the ledger until GitHub says it is over (migration 102), the purchase ahead of the order for one about to be lost, and the replay's model of GitHub's pickup deadline. The measurements are [What GitHub.com does with an assignment](../records/assignment-protocol.md) (U4, U8, U9) and [Keeping assignments, on replay](../records/kept-assignments.md).

## Context

On GitHub.com a tier's work arrives as `JobAssigned` with `runnerRequestId: 0`: it is the scale set's from the moment it is sent, with no offer and no acquisition. A tier advertises its steady ceiling (ADR-012), so the assignments of every tier together exceed the fleet, and an assignment billet cannot buy room for waits for a runner. Under `fair` and `hold` the admission order decides which waiting tier buys room as it frees, and refuses the others. Before this record, an assignment the order refused was declined: acknowledged with nothing bought, left for the pool's next reconciliation to buy for in its tier's turn.

What a declined assignment cost was measured on the reference deployment's week to 2026-11-29 (#950). Of 18,304 jobs, 5,496 (30%) waited at GitHub within 30 s of a multiple of five minutes, 860 job-hours, and most of the declines behind them were the order's (about 3,300 decline streaks for the order against 800 for no room). GitHub cancels an assignment no runner has taken five minutes after making it and assigns the job again under a new job id (U4), and a runner registered while assignments wait takes the oldest (U8, six of six). For 89% of those jobs the same tier bought a lease for other work in the five minutes before the reassignment, room coming a median 245 s into the window, and GitHub took a median 37 s (p90 121 s) from a runner's registration to giving it a job. So a declined job lost its whole five minutes whenever its tier's runner registered late in the window: the order held room until the waiter ahead of it bought, and by the time room came to the declined tier there was not time left to pair a runner. Two such cancellations can also end GitHub's offers of a job altogether (#911).

The owner decided on 2026-12-01 to keep a held assignment and launch its runner when its tier's turn comes, instead of declining it, built in four steps: measure what GitHub does with a kept assignment, record the commitment durably, bound its turn by that measurement, and prove it on the recorded week before production.

## Decision

### On GitHub.com there is nothing to acquire, so keeping is a record and a turn

The decision spoke of acquiring the assignment, and `AcquireJobs` is how a GHES scale set claims an offer. GitHub.com's assignments are never offered: `AcquireJobs` takes runner request ids, a direct assignment carries zero, and calling it with the ids of `JobAssigned` was the worst defect this project has had (`billet-github-protocol`'s measured facts). Nor does the scale-set client (`actions/scaleset` v0.4.0) offer any call that holds, extends, releases or gives back an assignment. To GitHub a "declined" assignment and a kept one are therefore the same thing, acknowledged with no runner, and what keeping can change is only what billet does next. So keeping an assignment is two things:

- **A durable record that billet owes it a runner.** Every direct assignment is written to `kept_assignments` (migration 102) before the message carrying it is acknowledged, with the tier, GitHub's job id, the run, the negative scheduler identity the job id holds, and when billet first received it. A redelivered message keeps the first receipt, so its five minutes never restart. A restart or a promoted standby reads the rows and goes on counting from them.
- **A turn bounded by GitHub's deadline.** A kept assignment no runner of its tier will take that has waited two minutes buys one runner ahead of the admission order.

GHES's offers are out of scope. An offer is acquired only against escrow billet already holds; acquiring one without it is the irreversible promise `billet-capacity` forbids, and under offers no tier is ever recorded waiting (#686), so the order never holds an offer back.

### A row ends only on GitHub's word

A kept assignment ends when a message's start or completion names its job id: a runner took it, it finished, or GitHub cancelled it (at its deadline, or a person's cancellation). Measured (U9, 2026-12-02): an assignment acknowledged with no runner is cancelled at its five minutes, and its reassignment sent, through a session closed and reopened, through a session abandoned and replaced, and through its scale set's deletion. A deleted scale set's cancellation never reaches billet: the job came to a scale set made again with the same label at the first assignment's deadline under a new job id, and nothing named the first one again. So `billet teardown` forgets a tier's rows once GitHub acknowledges deleting its scale set, and only then: a scale set absent from one runner group may still stand in another, its assignments still owed.

Nothing ages a row out. A row is no capacity: it holds nothing, releases nothing and authorises no teardown, and what it decides, when its tier buys, is bounded below, so a row whose end billet never heard costs a turn and never a lease.

### Two minutes, then one runner ahead of the order

A runner takes the oldest assignment waiting, so each of a tier's runners bound to no job yet, launching or idle, covers one of its oldest kept assignments, and the rest are the ones no runner will take. When the order refuses a tier, and the purchase that leaves each waiter ahead a lease of its own is refused too, a tier whose oldest such assignment has waited `KeptAssignmentUrgency` buys one lease past the line, which then covers it: one lease a kept assignment, never past GitHub's count, which the pool's loop is bounded by, still bounded by everything the allocator's escrow applies in its one transaction (the deployment ceiling, the tier's cap, its target's share, floors, the seal), and never while draining. A timer on the listener's clock wakes the loop when the next one turns urgent, since a long poll can hold the loop for most of a minute.

**The oldest debt goes first.** An urgent assignment goes past a waiter only when that waiter holds no kept assignment received no later than it. The first cut went past every waiter, and a tier whose backlog was older than two minutes then went past a wide waiter for good: a replay of a 2 vCPU job every 30 seconds against one whole-host job held the wide job for 1h18m50s, the whole stream, its own assignment cancelled every five minutes meanwhile, which can end GitHub's offers of it (#911). With the oldest debt first the same replay started it after 2m50s (`TestAStreamOfUrgentAssignmentsDoesNotStarveAWideWaiter`). Each listener tells the order when its oldest uncovered kept assignment was received, at the end of each reconciliation.

**Under `hold` a held host still only empties.** The purchase past the line keeps off the hosts held for others: what runs on a held host is what bounds its waiter's wait (#527), and every other host is open to the purchase anyway. Under `fair` the purchase is the zero `alloc.Purchase`, which leaves no waiter a lease.

**Two minutes is GitHub's five less what a purchase, a launch and a pairing take.** A launch took 30 to 65 s on a busy node (#708), pairing a median 37 s and a p90 of 121 s (#950), and U9's late runners bound the end of the window: a runner started 4m13s after billet received the assignment was given it, with its start reaching billet 5m03s after the assignment, the job's own id and no cancellation between. Two minutes leaves three for the rest, which covers the p90 pairing behind the slowest launch measured. A shorter bound would give the order's waiter less, and a longer one would lose more jobs to the deadline.

**The waiter the order protects pays for it**, which is the trade. The room a kept assignment buys out of turn is room the order was holding for a longer-waiting tier, and under `fair` that waiter's wait grows by what the job takes. Without this the job waits a whole five minutes and the room goes, later, to the same tier's newer work anyway (89% of the deadline waits measured): the room did not stay with the waiter either. [The replay record](../records/kept-assignments.md) measures the trade on the reference week.

### The replay models the deadline

Every replay before this one modelled none: an assignment billet declined was taken by the next runner minted on its set, which is the world with no deadline, so it could not measure this. `replay.Options.PickupDeadline` cancels an assignment no runner has taken by its deadline less the modelled boot and the 37 s pairing allowance (a runner is minted when its launch begins), assigns the job again under a new job id, twice, and keeps its third assignment, as U4 measured; and a runner takes the oldest assignment waiting (U8). The listeners tell time by the replay's clock (`server.WithListenerClock`), in every replay, so a kept assignment's two minutes are the replay's and two runs of a trace place alike.

## Consequences

- A tier whose work the order holds back still gets each job a runner within GitHub's five minutes when room exists for it anywhere the allocator allows, and loses none to the deadline for want of a turn. A job still waits when there is no room at all: its assignment is cancelled and kept again as the reassignment, which counts its own two minutes.
- The order is weaker than it was, by one purchase per assignment about to be lost whose debt is older than every waiter's it goes past. A wide waiter is passed only by assignments it has owed a runner for less long, and `billet_listener_kept_bought_out_of_turn_total` counts how often.
- A row whose end billet never heard costs at most one runner bought out of turn, which then covers it. That happens when a teardown forgets a set's rows while its listener still runs, or when GitHub's count runs ahead of the rows.
- Two counters and a log line say what happened: `billet_listener_kept_cancelled_total` and `GitHub cancelled a kept assignment no runner took` for an assignment the deadline took anyway, `bought a runner ahead of the admission order` for the purchase.
- The replay showed a cost the order already had (#1167): a waiter whose only assignment GitHub cancels at its deadline is released for that instant, because GitHub's count says its work is gone, and loses its place in line to whoever buys before its reassignment arrives. It is not changed here.

## What it does not do

- It does not keep a GHES offer.
- It does not tell GitHub anything: the advertisement, the acknowledgement and the session are what they were.
- It does not change how long a job waits when the fleet has no room, which is room's to decide (#758).
