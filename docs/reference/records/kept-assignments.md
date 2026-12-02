# Keeping assignments, on replay

What keeping a GitHub.com assignment and buying for it before its pickup deadline ([ADR-045](../decisions/adr-045-keep-an-assignment.md), #950) did to the reference deployment's own week, replayed through billet's real listener, allocator, placer and node over the simulated backend, with GitHub's pickup deadline modelled. Replayed on 2026-12-02 on the shared Linux test host.

## How it was replayed

**The workload** is the reference deployment's ledger, exported at 01:54 UTC on 2026-12-02 with `billet jobs export --since 168h` on its controller: 16,110 jobs that started and finished (16,189 assigned; 73 never started and 6 never reported complete were left out), with numbered stand-ins for every owner, repository, workflow, job name, tier label and target. Two tiers that only EC2 runs, which the simulated backend cannot model, were left out with their 8 jobs (`BILLET_REPLAY_DROP_REMOTE=1`), and so was the EC2 host, leaving 16,102 jobs on the deployment's Firecracker host of 180 vCPU and its macOS host of 16, under the deployment's ceiling of 228 vCPU and 618 GiB and its admission order, `fair`. The stand-in for the first target was named back to `default`, which a fleet document requires of its first target. Only aggregate numbers leave the host.

**GitHub's deadline is modelled** (`replay.Options.PickupDeadline`, 5 minutes), as measured ([What GitHub.com does with an assignment](assignment-protocol.md), U4, U8, U9). An assignment no runner has taken is cancelled at its deadline and the job assigned again under a new job id, twice, and its third assignment kept. A runner takes the oldest assignment waiting that it can still be given: one minted at least the boot (30 s) and the pairing (37 s, the reference week's median) before that assignment's deadline. One minted too late waits, and takes the next assignment made. The listeners tell time by the replay's clock and are woken at each assignment's two minutes, as billet's own timer wakes them.

**Before and after differ in billet alone.** Before is the commit before the listener change (a27a9ea26), with this commit's replay harness laid over it, so both ran the same model of GitHub. After is this commit. Both ran under `TMPDIR` on tmpfs at low priority, beside each other.

The tables give each shape's queue wait from the job's arrival (GitHub's queue time) to its start, nearest rank, and the waiting the week did in all.

## What it measured

RESULTS

## What it does not say

- **The admission queue is on the wall clock** while the replay compresses time, so a waiter never goes stale in it and the order holds harder than a deployment's does.
- **The pairing is the median.** At GitHub's p90 of 121 s more of the purchases out of turn would come too late, in both arms.
- **A waiter released at its own cancellation** (#1167) loses its place in both arms.

## Reproducing it

`TestComparePolicies` in `internal/replay` with `BILLET_REPLAY_COMPARE=file`, `BILLET_REPLAY_TRACE` and `BILLET_REPLAY_FLEET` naming the export, `BILLET_REPLAY_POLICY=fair`, `BILLET_REPLAY_DEADLINE=5m` and `BILLET_REPLAY_DROP_REMOTE=1`, once from each commit with the same `internal/replay`.
