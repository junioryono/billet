# Keeping assignments, on replay

What keeping a GitHub.com assignment and buying for it before its pickup deadline ([ADR-048](../decisions/adr-048-keep-an-assignment.md), #950) did to the reference deployment's own week, replayed through billet's real listener, allocator, placer and node over the simulated backend, with GitHub's pickup deadline modelled. Replayed on 2026-12-02 on the shared Linux test host.

## How it was replayed

**The workload** is the reference deployment's ledger, exported at 01:54 UTC on 2026-12-02 with `billet jobs export --since 168h` on its controller: 16,110 jobs that started and finished (16,189 assigned; 73 never started and 6 never reported complete were left out), with numbered stand-ins for every owner, repository, workflow, job name, tier label and target. Two tiers that only EC2 runs, which the simulated backend cannot model, were left out with their 8 jobs (`BILLET_REPLAY_DROP_REMOTE=1`), and so was the EC2 host, leaving 16,102 jobs on the deployment's Firecracker host of 180 vCPU and its macOS host of 16, under the deployment's ceiling of 228 vCPU and 618 GiB and its admission order, `fair`. The stand-in for the first target was named back to `default`, which a fleet document requires of its first target. Only aggregate numbers leave the host.

**GitHub's deadline is modelled** (`replay.Options.PickupDeadline`, 5 minutes), as measured ([What GitHub.com does with an assignment](assignment-protocol.md), U4, U8, U9). An assignment no runner has taken is cancelled at its deadline and the job assigned again under a new job id, twice, and its third assignment kept. A runner takes the oldest assignment waiting that it can still be given: one minted at least the boot (30 s) and the pairing (37 s, the reference week's median) before that assignment's deadline. One minted too late waits, and takes the next assignment made. The listeners tell time by the replay's clock and are woken at each assignment's two minutes, as billet's own timer wakes them.

**Before and after differ in billet alone.** Before is the commit before the listener change (a27a9ea26), with this commit's replay harness laid over it, so both ran the same model of GitHub. After is this commit. Both ran under `TMPDIR` on tmpfs at low priority, beside each other.

The tables give each shape's queue wait from the job's arrival (GitHub's queue time) to its start, nearest rank, and the waiting the week did in all.

## What it measured

Both arms started all 16,102 jobs and left none queued. Each took the same charged shares (24% of vCPU, 30% of memory) and the same 181.8 empty host-hours over its 168.48 hours, with no host left empty while a job that fit it waited.

| Shape | Jobs | p50 before | p50 after | p90 before | p90 after | p99 before | p99 after | Max before | Max after |
|---|---|---|---|---|---|---|---|---|---|
| 1 vCPU | 7,557 | 1m7s | 1m7s | 6m8s | 4m8s | 32m56s | 16m38s | 44m8s | 29m46s |
| 2 vCPU | 3,184 | 1m7s | 1m7s | 6m11s | 4m57s | 27m1s | 18m47s | 41m36s | 28m31s |
| 4 vCPU | 2,091 | 1m7s | 1m7s | 8m5s | 6m25s | 44m58s | 26m34s | 54m50s | 31m56s |
| 6 vCPU | 144 | 1m7s | 1m7s | 1m7s | 1m7s | 12m7s | 12m7s | 20m49s | 20m49s |
| 8 vCPU | 2,666 | 1m7s | 1m7s | 9m11s | 9m0s | 29m2s | 23m29s | 40m16s | 35m28s |
| 16 vCPU | 460 | 1m7s | 1m7s | 4m14s | 8m19s | 13m19s | 21m7s | 19m42s | 25m47s |

| | Before | After |
|---|---|---|
| Total queue wait (job-hours) | 834.8 | 669.8 |
| Pickup deadlines missed | 3,001 | 2,336 |
| Jobs that missed exactly one | 859 | 900 |
| Jobs that missed two or more | 1,071 | 718 |
| Jobs refused at least once | 4,543 | 4,518 |

**The week waited a fifth less, and a third fewer jobs were cancelled twice.** A job GitHub cancels twice unrun is the one it may stop offering (#911), and 353 fewer of them came to that. The tail of every shape up to 8 vCPU shortened, the 4 vCPU p99 by 18 minutes.

**The widest shape paid for it.** The 16 vCPU tier's p50 held at 1m7s, but its p90 grew from 4m14s to 8m19s and its p99 from 13m19s to 21m7s. While a 16 vCPU job waits for a whole host, an urgent small assignment whose debt is older than the wide job's own buys room past it, and each such purchase puts the whole host further off. The oldest-debt rule bounds this, never removing it: a wide job whose own assignment is older is not passed.

**The gate tripped and was overridden by decision.** The change was to come back before merging if the wide tier's p99 worsened by more than the smaller of 20% and 60 seconds. It worsened by 7m48s (59%), and its p90 by 4m5s. The decision, taken on 2026-12-02 on these numbers, was to merge: the week's total wait fell 20%, missed deadlines 22% and jobs cancelled twice 33%, which is what #950 exists for, and the wide tail's growth is bounded by the oldest-debt rule and explained. A follow-up measures a bound on how long an urgent purchase may keep a waiter waiting, against this "after", to win the wide tail back.

## What it does not say

- **The admission queue is on the wall clock** while the replay compresses time, so a waiter never goes stale in it and the order holds harder than a deployment's does.
- **The pairing is the median.** At GitHub's p90 of 121 s more of the purchases out of turn would come too late, in both arms.
- **A waiter released at its own cancellation** (#1167) loses its place in both arms.
- **A run's REST record is not modelled.** billet reads one once GitHub cancels a job no runner took, to tell a job GitHub stopped offering (#911); the replay answers it not found, which billet reads as could-not-tell, so neither arm decided a job stranded or re-ran one.

## Reproducing it

`TestComparePolicies` in `internal/replay` with `BILLET_REPLAY_COMPARE=file`, `BILLET_REPLAY_TRACE` and `BILLET_REPLAY_FLEET` naming the export, `BILLET_REPLAY_POLICY=fair`, `BILLET_REPLAY_DEADLINE=5m` and `BILLET_REPLAY_DROP_REMOTE=1`, once from each commit with the same `internal/replay`.
