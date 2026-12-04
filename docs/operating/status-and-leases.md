# Status and leases

Every operator command reaches the ledger without taking the exclusive lock the control plane holds, so all of these work against a live deployment. A command that only reads never waits for the write lock, so `status` and `leases` answer immediately however busy the deployment is.

## `billet status`

```text
admission open
capacity  2 of 8 vCPU, 8GiB of 32GiB, 1 open leases
tier      billet-2vcpu-ubuntu-2404
          discovery 1, pending 0, launching 0, idle 0, running 0, cleanup 0, unknown 0
          reserved floor 0, additional headroom 0
          advertisement last confirmed 1, sent 1, exchange confirmed (observed 2026-09-13T12:00:00.000000000Z)
held      none
```

In order: whether admission is open or sealed, and by whom; any force-destroy in progress; the rollout line, if one is running; which controller holds the deployment and its fencing epoch; capacity used against the deployment ceiling and the open leases; each tier's capacity breakdown, grouped by GitHub target; the deployment-wide cost peak across cloud nodes; and the node inventory, protocol and compute-proof reports.

The tier counts are leases: **discovery** is escrow the listener still holds, including backing awaiting withdrawal; **pending** is an acquisition commitment or an assigned lease that has not entered launch; **launching** is compute being started, whose launch the listener has not yet seen return; **idle** is compute whose runner is registered with GitHub and has no job; **running** is compute whose runner GitHub says started a job; **cleanup** is custody, teardown or quarantine, or a runner being retired; **unknown** is a capacity-phase lease absent from the listener's last ownership observation, or a runner record in a state this report does not know or naming another tier. A launched lease stays in the `launching` phase while GitHub gives its runner work, so idle and running are read from the lease's runner record rather than its phase. They count ledger records, not a node's inventory: a node's own running count also includes compute in cleanup and a launch whose runner is not yet recorded. The phase alone cannot separate discovery from pending, because acquiring a job does not change a capacity lease's ledger phase. Counts use only leases still open in the ledger, so an old listener observation cannot resurrect a released lease.

**Reserved floor** is the configured operator guarantee, not an extra set of leases to add to those counts. **Additional headroom** is what the allocator could grant beyond every existing charge and protected floor. In the example, the node contributes only 2 vCPU and 8GiB, so the discovery hold leaves zero additional headroom even though the deployment ceiling is larger. `0 additional headroom` does not mean zero advertised capacity: every tier advertises up to what the configured ceiling could run of its shape, whatever is free at the moment, and an assignment that finds no room waits for it. `held none` means no compute-cleanup holds, not no discovery holds.

The advertisement is the listener's **last confirmed** completed exchange and its latest **sent** value, with the exchange state and observation time. During a lower-capacity poll, the sent value can be below the last confirmed value while backing remains charged. A failed exchange is **ambiguous** and retains the last confirmed value; the report cannot tell whether GitHub received the attempted value. A missing observation is **unknown**, never zero. These are dated observations, not a live read from GitHub; a stopped controller leaves its last observation behind. A host that is not live is one the control plane has not heard from within its silence window; its compute may still be running and its capacity stays charged.

Every tier advertises at once and holds nothing while idle. A lease is bought when a runner is about to start, so the discovery count is normally zero; escrow bought for an offer or an assignment that did not use it is released after that message is handled. Explicit `reserved` floors still protect their configured room. When the fleet is full, an assigned job waits at GitHub and starts on a later poll once running work has finished and released its capacity.

A tier with work it could not buy room for says so, on a line of its own:

```text
          waiting 3 job(s) for room, oldest since 2026-09-20T11:40:00Z
```

**That line is the only place a queue is visible.** Nothing is reserved for an idle tier, so in the ledger a tier with three queued jobs and a tier nobody has asked for are the same shape: both hold nothing and both advertise their ceiling. The count is what GitHub has assigned beyond what this tier could start, and the timestamp is when it first could not start it — not when the observation was written, so it reads as the age of the oldest wait. It is absent when nothing is waiting, and a control plane older than this field reports nothing rather than a queue of zero.

Which waiting tier takes that room is `server.admission_order`. Under `fair`, the default, it goes to the tier that has waited longest (since its last purchase: a waiting tier that buys goes to the back, so waiting tiers take turns), and no other tier buys until that tier's shape fits, unless what it buys still leaves each competing waiter ahead of it that is making progress room for one lease of its own: a large shape only ever fits when several small jobs end together, so first-come starves it on a fleet that is never idle. The freed room therefore sits idle while it accumulates, for as long as the longest job already running, provided the waiting tier's listener is there to buy it. A tier stops holding the line as soon as its demand is served or GitHub's count says the work was cancelled, and also while its listener has made no admission progress for three minutes (a refused reconciliation, or a launch starting or finishing, counts; a single launch that takes longer than that lets other tiers past until it returns). That is the 2026-09-23 stall: the longest waiter's listener sat on a dead connection to GitHub for 18 minutes, and every tier sharing its host declined every assignment with most of the fleet free. Such a waiter keeps its place and holds the line again as soon as it progresses. When a waiter's last published progress is older than that, the report adds a line beneath its waiting line (illustrative output):

```text
          waiting 1 job(s) for room, oldest since 2026-09-23T15:48:42Z
          NO ADMISSION PROGRESS PUBLISHED for 18m2s (last 2026-09-23T15:58:38Z): other tiers may buy ahead of it until it progresses
```

That line is an observation, not the queue's decision: a stalled listener cannot publish that it has stalled, so `billet status` compares the last progress it did publish with its own clock. The listener publishes once a poll, so the queue can have seen a launch start or finish that the report has not yet shown. Under `fill` anything that fits starts instead, and the largest shape may wait indefinitely.

A waiter holds back only the tiers it competes with: those its shape could be placed on a shared host with, every tier while the deployment ceiling (`server.max_vcpu`, `max_memory`) is what refuses it (its own hosts have room the ceiling will not let it use, so any purchase anywhere takes what it waits for), and the other tiers of its own target when that target has a share. A tier waiting for a host that is full, such as a Mac whose macOS VM slots are taken, does not hold a tier on another machine, however close the ceiling is to the hosts' total.

**Which of the two refuses a waiting tier is printed beneath its waiting line**, because a starved tier and a full fleet otherwise read the same. When the admission order is holding freed room for an older waiter, the report names it; when the allocator had no room, it says which limit binds (illustrative output):

```text
          waiting 10 job(s) for room, oldest since 2026-09-25T17:21:36Z
          behind repo-8vcpu, waiting since 2026-09-25T17:20:00Z: the admission order holds freed room for it
```

```text
          waiting 2 job(s) for room, oldest since 2026-09-25T17:21:36Z
          last purchase refused: the allocator has no room: no room on its hosts (ubuntu-01)
```

The allocator's reasons are the admission seal, the tier's own `max_concurrent`, its target's share, the deployment ceiling, the share and the ceiling together, a shape no live host can place, and no room on the hosts it fits; every one that binds is named. The allocator's line is printed for a tier with work it could not buy for whether or not it waits in line: a tier at its own `max_concurrent`, or whose shape no live host places, never holds a place in line (room freed elsewhere cannot help it), so it has no waiting line and this is the one line that says why its work is not starting. A control plane older than these lines prints neither, which is not the same as neither being true. The control plane's log carries the same reason on each assignment it could not buy a runner for yet (`reason=` and, when the order refused, `held_by=`), and a pool reconciliation that bought nothing logs `assigned work is waiting: a purchase for it bought nothing` once each time its reason changes.

Such an assignment is kept, not given back: on GitHub.com nothing gives one back, and GitHub cancels one no runner has taken five minutes after making it and assigns the job again, however soon room frees ([ADR-048](../reference/decisions/adr-048-keep-an-assignment.md)). So once one has waited two minutes with no runner coming for it, its tier buys one runner ahead of the order, which still has to fit the allocator's limits above, and logs `bought a runner ahead of the admission order`; the tier the order held that room for waits for the next. One GitHub cancels anyway, because no room came within the five minutes, logs `GitHub cancelled a kept assignment no runner took`, and its reassignment is kept afresh.

**Taking turns is fair between tiers, not between jobs.** On a full fleet a waiting tier whose turn it is buys one pool pass (up to four leases on a Firecracker-only tier) before it goes to the back, and GitHub hands a tier's new runner to that tier's own queue, roughly in order. So a job waits behind its own tier's backlog as well as behind a larger waiter the order is holding room for: on 2026-10-16 a 2 vCPU tier with 20 to 33 jobs queued at GitHub waited up to 52 minutes while a 16 vCPU tier with one or two queued started in three ([Queue wait on a shared node](../reference/records/shared-node-queue-wait.md)). `billet jobs wait` splits each tier's wait into GitHub's part, the wait for room and the launch; a long wait for room with a short launch says the room was taken, by a full fleet or by a larger waiter the order was holding it for, and `billet status` says which while the tier is waiting. More room shortens the total, through more capacity or jobs that hold their lease for less time, and so can an order that does not hold usable room idle; a target's share, `server.admission_order: fill`, or an order by job age rather than by tier, which billet does not have, decide which jobs carry the wait.

**A `cache` line** names each host whose breaker has stopped it asking its site's store, for how long and how many failures of which kind opened it, or that it is on probation; one more line counts the hosts using theirs. It is that host's own last word under its current registration, and a host that has said nothing gets no line. Its new jobs start cold ([When a store stops answering](build-caches.md#when-a-store-stops-answering)), which is why they can run slowly with nothing else here looking wrong.

## `billet leases`

| Command | Shows |
|---|---|
| `billet leases held` | every lease whose compute is not confirmed gone: running jobs, custody a healthy node is tending, teardowns not yet confirmed, and quarantine, each with its node, phase and age |
| `billet leases quarantined` | only the capacity held for compute nobody has accounted for |
| `billet leases failures --since 24h --limit 50` | jobs GitHub did not report as succeeded on leases billet's own infrastructure had disrupted |
| `billet leases release <lease> --force` | hand the capacity back on your assertion that its compute is gone |

**Custody** is compute billet cannot account for and nothing else in the process is managing: a container that survived a restart and is talking to GitHub on its own, or a launch that failed ambiguously. **Teardown** is a destroy that was asked for and not yet confirmed stopped; on EC2 a terminate request is accepted before the machine stops, so every EC2 teardown spends a minute or two here. **Quarantine** is a lease whose holder stopped heartbeating while something was running behind it; the capacity stays charged to its host, because expiry proves the control plane stopped hearing from something, never that the container stopped.

Quarantine resolves itself in the ordinary case: the host destroys the compute and says so, or reports what it is actually running on its next sweep and the quarantined lease is absent from that report. `billet leases release --force` records your assertion instead. Quarantine is resolved immediately because it has no holder; a live custody holder receives the request through its next heartbeat, drops its local obligation and releases the lease itself. Force, because nothing has confirmed anything: if you are wrong, that slot is sold twice.

## Reading many jobs back

`billet jobs show` reads one lease. `billet jobs stats` answers which pipeline got slower this week, whether a job got flakier after it moved tier, and which repository uses the fleet, each group's figures beside the same window before it. A number leads to a job: each duration percentile names the lease that holds it. `billet jobs site --out DIR` writes the week's jobs as a directory of linked pages that opens from disk with networking off, to hand to someone or show where the control plane is out of reach: an index that sorts and filters in the page, each job's `billet jobs show --html` page, and the workflow, node and tier views of `billet jobs stats --html`, each group leading to its jobs ([an example](../_static/examples/jobs-site/index.html)). `billet jobs rightsize` says which jobs are idle on a large tier, CPU-bound on a small one, or near their memory limit, with the thresholds it used in its own output, and `billet migrate workflows --rightsize` applies what it recommends to the `runs-on` lines. The [CLI reference](../reference/cli.md) defines every figure.

Each reads only what was recorded. Flakiness needs the run attempt, which the control plane reads from GitHub in the day after a job starts, so jobs from before it kept one, jobs of a run larger than it reads, and re-runs of a job that ran elsewhere are not judged, and the report counts them. A recommendation needs `node.monitoring`, and reads each run's per-sample series, so it is made from the runs within `server.job_detail_retention`: with none, a job gets no recommendation rather than one inferred from zeros. Its memory figure is what the job's own VM reported, with `node.monitoring.guest` on, because the host's peak counts the page cache; without the VM's report a job can be called idle only when even the host's peak is small. Neither report changes anything.

## What `leases failures` is and is not

It shows two facts side by side and no verdict between them: GitHub's own result for the job, and what billet's infrastructure was doing at the time (the host stopped answering, the guest went missing from an inventory, the machine was reclaimed by a spot interruption, the job was destroyed under a custody bound). billet cannot tell a broken host from a broken build from this alone, and it **re-runs nothing here by default**, because a re-run is a side effect on your repository and a deploy must not happen twice because a machine went away. Every runner in this ecosystem fails-and-stops on a lost runner; what billet owes the person whose build went red is the one thing only billet knows. A restart of billet itself is deliberately not recorded as a disruption, because adopted jobs routinely finish green.

## Re-running a job billet ended

A tier can ask for more: `retry: {disrupted: 1}` lets billet ask GitHub to re-run a job it ended, up to that many times for one workflow run. The App needs `actions: write`, which `billet github-app create --actions-write` asks for; on an App that already exists, add the permission on the App's settings page and accept it on the installation, and `billet check` says when it holds what the tiers need. [ADR-029](../reference/decisions/adr-029-rerunning-disrupted-jobs.md) holds the decision.

A job is re-run only when all of these are true:

- The ledger recorded a disruption from the closed list while the job could still have been running: `reclaimed`, `guest-absent`, `root-pool-full` (its node stopped it because the pool its root disk was on ran out of space, which no job's own disk can do alone, [ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)), or `egress-unrestored` (its node stopped it because its network allowlist's rules had been removed by something other than billet and could not be put back, so its run cannot pass for one under its list, [#1450](https://github.com/billet-dev/billet/issues/1450)). Not `node-forgotten`, because a host cut off by a partition goes on running the job. Not `held-past-limit`, because `node.max_custody` is a bound an operator chose and a job that hangs would meet it again. Not an operator's `billet force-destroy`, because a person chose that.
- The job ended after its tier started asking: a job already red when `retry.disrupted` was set is not re-run because the config changed.
- GitHub's own record of the job shows its runner was lost: the job concluded `failure`, a step never finished, and no step concluded `failure`. A job that failed on its own never leaves that record, and neither does a runner stopped gracefully, which GitHub records exactly as a job's own failure, so such a job stays red.

The `RE-RUN` column of `billet leases failures`, and the `failure` line of `billet jobs show`, say what was decided:

| Decision | What it means |
|---|---|
| `requested` | GitHub accepted a request that covers this job |
| `unconfirmed` | a request that covers this job may have landed, and GitHub could not be read to say: a read failed after a day, or no target this control plane serves can read the run after a day, or the run went unread, refused or throttled for two; it is counted as one that did |
| `unproven` | GitHub's record does not show a lost runner, so the job may have failed on its own |
| `mixed` | several jobs were proved beside a failed job billet must not run again (one that failed on its own, or one past the window), and neither of GitHub's two requests can run them without it |
| `limit` | the run already had every re-run the tiers of the jobs it would run again allow |
| `superseded` | the run's latest attempt is a later one than the job's: a person re-ran it, or a request of billet's own made before the job's result arrived |
| `expired` | nothing could be decided within a day of the job's result, or a request was not sent within a day of being decided, or a tier it covers stopped asking for re-runs and asked again before it was sent |
| `failed` | GitHub did not accept the request in five sends, read the run after each; the log says why |

A dash is nothing decided: a tier that did not ask, or a run that has not finished. A run is decided only once every job of it has finished, because GitHub refuses a re-run of one still going, and a failed request is retried with a backoff and never holds up scheduling. `billet_job_reruns{tier,decision}` counts the last day's decisions.

## `billet check`

Validates the config and the state directory, proves the App key signs a JWT GitHub accepts and the App is installed with exactly the requested permissions, checks every trusted tier's runner group, reports each registered node's site and liveness, reports which of a tart node's images are missing and whether softnet is granted, reports the newest backup's age when `backup.s3` is set, reports an EC2 node's conservative cost peak, and refuses a Ceph cluster that would clone the old way. `--authorize` also dry-runs a launch against AWS. It works while the control plane is running, and `billet local up` refuses to start a server until it has passed.

## Restarts

| Action | Control-plane restart? |
|---|---|
| a machine reconnecting | no |
| admitting a new machine | no |
| reclaiming stranded capacity | no |
| adding or changing a tier | yes |
| changing `nodes:` policy | yes |
| changing `sites:` | yes |

A newer CLI against an older running control plane refuses to migrate the schema it is mid-transaction against and tells you which side to restart. A stopped deployment is migrated by whoever opens it first, so upgrade the server binary when you upgrade the CLI ([Upgrades](upgrades.md)).
