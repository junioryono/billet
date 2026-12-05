# Metrics

Each role can serve Prometheus metrics: the control plane from `server.metrics`, a node from `node.metrics`. Neither does unless its block is in `billet.yaml`. There is no default address, and a configuration without the block opens no port.

```yaml
server:
  # ...
  metrics:
    listen: 127.0.0.1:9180

node:
  # ...
  metrics:
    listen: 127.0.0.1:9181
```

The endpoint serves `/metrics` in the Prometheus text format. It binds when the process starts, before a standby waits for the controller claim, so a standby can be scraped too. A port that is already taken stops the process at startup with an error naming the address. An upgrade probe never serves metrics, because the service it runs beside holds the port.

## What is served

| Metric | What it is |
|---|---|
| `billet_build_info{version,revision,role}` | always 1; the running binary's version and revision, and whether this process is the `server` or the `node` |
| `go_*` | the Go runtime: goroutines, heap, garbage collection |
| `process_*` | the process: CPU seconds, resident memory, open file descriptors (Linux) |

The control plane also reads its ledger at every scrape, through the same reports `billet status` prints. No lease or job id is ever a label.

| Metric | What it is |
|---|---|
| `billet_tier_leases{tier,state}` | open leases by what they are doing: `discovery` and `pending` (capacity bought, no runner yet), `launching`, `idle` and `running` runners, `cleanup`, or `unknown` (a lease whose state could not be established: capacity the listener's report does not classify, or a runner whose record names another tier or a status billet does not know) |
| `billet_tier_floor{tier}` | the tier's configured floor |
| `billet_tier_headroom{tier}` | how many more of the tier's runners the allocator would grant right now |
| `billet_tier_advertised{tier}` | the capacity the tier's listener last told GitHub, from its last completed exchange; absent until it has completed one |
| `billet_tier_waiting{tier}` | how much of GitHub's assigned work the tier could not buy capacity for, as its listener last reported; absent until the listener has published a report |
| `billet_tier_waiting_seconds{tier}` | how long the tier has been waiting, while it is |
| `billet_tier_report_age_seconds{tier}` | how old the listener's last published report is; a listener that has stopped leaves a report that only ages. A report from a clock ahead of this one is age zero |
| `billet_nodes{state}` | registered hosts: `live`, `offline` or `decommissioned` |
| `billet_efs_home_tunnel{node,state}` | each node that runs workspaces, by its tunnel to the EFS homes as its current process last answered the controller's probe ([#1184](https://github.com/billet-dev/billet/issues/1184)), judged as `billet check` judges it: `reached` and `not_reached` count the mount targets it reached over TLS or did not, and `unchecked` is 1 for a node whose tunnel could not be told (no answer since it registered, one older than 30 minutes or of another file system, or a wire older than 73), with both counts 0. It counts the mount targets the controller last asked, so a target EFS lists since shows only once the next probe asks it, within its ten minutes; `billet check` also holds each answer to the targets EFS lists now. Reached over TLS shows reach, not that a credential is enforced. Alert on `not_reached > 0` or `unchecked > 0`. Absent unless `server.workspaces.homes.backend` is `efs` |
| `billet_scrape_up{source}` | 1 when the source was read for this scrape: `ledger` for the gauges above, `github` for the REST budgets below, which are held in memory and always read; 0 when it could not be, in which case the gauges above are left out rather than reported as zero. A read is bounded at five seconds, and while one that overran is still running no other starts; a listener report that cannot be decoded fails the read too |
| `billet_ledger_write_wait_seconds` | how long each write waited for the ledger's single writer slot (a histogram); a rising tail is scheduling queueing behind other writers |
| `billet_ledger_write_held_seconds{outcome}` | how long each write held the slot, `committed` or `rolled_back` (a histogram) |
| `billet_ledger_write_busy_retries_total` | each time a write found the slot taken and tried again |
| `billet_job_queue_wait_seconds{tier}` | how long each job waited, from GitHub's queue time to billet recording its start (a histogram, buckets from 5 seconds to 6 hours), observed once a job when the ledger first holds both. The queue time is GitHub's clock and the start billet's, so a wait is only as exact as the two agree. A job with no GitHub queue time is not observed. The histogram counts what this process saw since it started; `billet jobs wait` reads the same waits from the ledger and splits them into their parts |
| `billet_job_queue_wait_negative_total{tier}` | jobs whose start on billet's clock came before their queue time on GitHub's: the clocks disagreed by more than the wait. Counted here and kept out of the histogram, where it would read as no wait |
| `billet_job_reruns{tier,decision}` | jobs billet disrupted whose re-run was decided in the last day, by what was decided (`requested`, `unconfirmed`, `unproven`, `mixed`, `limit`, `superseded`, `expired`, `failed`). Read from the ledger at each scrape, and absent where nothing was decided. `failed` is a re-run GitHub never accepted, which is the one to alert on, and a run of `unconfirmed` says GitHub could not be read, as a suspended App or a revoked key cannot |
| `billet_jobs_stranded{tier}` | jobs GitHub stopped offering, decided in the last day: a launch billet could not start whose job GitHub still lists as queued with no runner and will not offer again ([#911](https://github.com/billet-dev/billet/issues/911)). Read from the ledger at each scrape, and absent where none was decided. Any value is worth an alert: on a tier without `retry.stranded` such a job stays queued until a person cancels and re-runs it |
| `billet_stranded_recoveries{tier,state}` | recoveries of stranded jobs on tiers that set `retry.stranded`, by state: every one still under way (`cancelling`, `rerunning`), however old, and those that settled in the last day (`recovered`, `superseded`, `failed`, `expired`). Read from the ledger at each scrape, and absent where there is none. `failed` and `expired` are the ones a person finishes by hand |
| `billet_application_webhook_deliveries{state}` | the deliveries of applications' events to their webhooks ([Applications](applications.md#events-and-webhooks)), every application's together, by state: `pending`, `delivered`, or `failed`, one given up on after eight tries or refused outright. Read from the ledger at each scrape; a settled delivery is kept a week, and the series is absent until a webhook is owed one. A rising `failed` is an application's endpoint that is not hearing; `billet applications webhook <application> show` says whose and why |
| `billet_alert_notices{destination,state}` | the notices `server.alerts` owes or owed each destination, by state: `pending`, `delivered`, or `failed`, one given up on after five tries or refused outright. Read from the ledger at each scrape; a settled notice is kept eight days. A rising `failed` is a destination that is not hearing about jobs; `billet alerts list` says why ([Alerts](alerts.md)) |
| `billet_listener_poll_seconds{tier}` | how long each answered poll of GitHub took, a message or none (a histogram). A long poll with nothing to deliver waits about 50 seconds, so most of this is GitHub having nothing to say. A poll that failed is left out |
| `billet_listener_poll_gap_seconds{tier}` | from one poll's answer to the next poll being sent: how long nothing was asking GitHub for this tier's messages (a histogram). A rising tail is a tier that has stopped hearing its jobs start and finish, and its finished guests stay charged meanwhile. Compare it with `billet jobs show`, which needs GitHub's own times beside it |
| `billet_listener_message_handling_seconds{tier}` | how long the listener took to handle each message GitHub delivered (a histogram). A message that failed partway is observed too, with the time it took to fail |
| `billet_listener_teardown_seconds{tier}` | from a finished job's completion being handed to the cleanup loop to that loop settling it, retries included (a histogram): how long a finished guest stayed charged after billet heard it finished. A destroy waits behind the node's launches, so a rising tail with a healthy `billet_listener_poll_gap_seconds` is a node that is busy rather than a tier that has stopped listening. Absent for a listener that tears down on its loop, which only a harness does. When the destroy leaves the guest in the node's custody, this ends there rather than when the guest is gone |
| `billet_listener_assignments_kept_total{tier}` | direct assignments the tier kept (a counter): acknowledged with a runner owed, until a runner takes each or GitHub ends it ([ADR-048](../reference/decisions/adr-048-keep-an-assignment.md)). Each is counted once, so a redelivered message adds nothing. Absent on GHES, whose offers are not kept, and until a tier has kept one |
| `billet_listener_kept_bought_out_of_turn_total{tier}` | runners bought ahead of the admission order for a kept assignment no runner would take that had waited two minutes, so it is taken before GitHub's pickup deadline (a counter). Each is room another tier the order held it for did not get: compare it with that tier's `billet jobs wait` |
| `billet_listener_kept_cancelled_total{tier}` | kept assignments GitHub cancelled before any runner took them (a counter): at their pickup deadline, five minutes after GitHub made them, after which GitHub assigns the job again under a new job id, or by a person. A steady rise on a tier that buys out of turn is room that did not come within the five minutes, which the allocator's reason in `billet status` names |
| `billet_edge_preview_stripped_total{reason}` | requests addressed to a workspace's preview host that carried what an identity front end covering the preview domain adds, counted as each arrives (a proxied request is sent to the guest without them; a hand-off or a refusal sends the guest nothing), by `reason`: `cloudflare_access` (Cloudflare Access's `Cf-Access-` fields or its cookies), `assertion` (a configured issuer's assertion header or cookie) or `issuer_token` (a trusted issuer's token for the edge's own audience in a field named like `authorization`). A request showing several reasons counts once under each. A count is strong evidence the preview contract ([ADR-045](../reference/decisions/adr-045-preview-contract.md)) is not kept, unless a client sent such a field itself; `billet check` warns while it is not zero. Every reason is reported at zero from the start; a control plane serving no previews counts none, and the edge reads nothing to count when no `server.metrics` endpoint is configured, though it still warns |
| `billet_github_rest_limit{installation}` | an App installation's hourly REST budget, as GitHub stated it in its last answer to a request billet made with the installation's token; `installation` is the configuration's `installation_id`. A 401 states nothing about the installation (on 2026-10-20 GitHub's 401 carried no budget at all). Nor does an answer whose reset lies more than an hour and five minutes after billet read it, longer than GitHub's window. Absent until such a request has been answered, so a deployment whose control plane has not yet checked a runner group, read a run or read a queue time has none. Targets that share an installation report it once, and answers that arrive out of order are put back in order: the latest hour's, and within it the lowest remaining |
| `billet_github_rest_remaining{installation}` | what was left of that budget at that answer. Every client of the installation draws on it, not only the control plane: among billet's, the runner-group checks, the offline-runner inspection, the cache authority's run and branch reads, the scale-set client's registration-token requests, commands such as `billet jobs show` and `billet check`, and the queue-time sweep, which starts no run's read through an installation with less than a fifth of its limit left until the hour resets (a read already started finishes: at most eight pages, each with any redirect GitHub answers it with) |
| `billet_github_rest_used{installation}` | how much of it had been used at that answer |
| `billet_github_rest_reset_timestamp_seconds{installation}` | when GitHub starts the installation's next hour, in Unix seconds |
| `billet_github_rest_stated_timestamp_seconds{installation}` | when billet read the answer the four above come from, in Unix seconds: they are as old as this, and an installation billet has not called since its hour reset still shows the old hour's numbers |
| `billet_github_rest_requests_total{installation,operation,answer}` | each request billet made with the installation's token, by what it was for (the client's fixed operation names, such as `list the run's jobs` or `get runner-group policy`) and GitHub's answer: `2xx`, `3xx`, `4xx`, `5xx`, or `none` when no answer came (an answer whose body broke off or exceeded billet's bound is counted by its status, and each redirect a request follows is an answer of its own). The token exchange is answered from the App's own budget and is not counted. Nor is anything the scale-set client makes, its sessions, long polls and runner calls among them; what of that reaches GitHub's REST API still draws on the budget `billet_github_rest_remaining` reports |

A standby serves the ledger's gauges too: it reads the same ledger, and they show what the active controller has recorded. It makes no GitHub request, so it has none of the `billet_github_rest_*` series, and an alert on one that is absent fires on every standby.

A node with `node.monitoring` also counts how its job sampler keeps up, as the sampler does it. Without `node.monitoring` they stay at zero. No lease or job id is a label here either; a job's own gaps are in its series, which `billet jobs show` lists.

| Metric | What it is |
|---|---|
| `billet_node_usage_tick_seconds` | how long each tick of the sampler took to read every job it measures (a histogram); a tick near the sampling interval is one about to miss the next |
| `billet_node_usage_gaps_total{cause}` | intervals of a job's series the sampler did not see, by cause: `missed_tick`, `slow_read`, `failed_read`, `late_first_read`, `counter_fell`, `handover` and the rest the [configuration reference](../reference/configuration.md) lists, each reported from the start at zero. Counted as the sampler keeps the sample that ends one (a counter that fell and the catch-up after it among them) or marks earlier ones; a job's last interval, which its final read decides, is not counted |
| `billet_node_usage_io_bounded_total` | reads of a job's disk written that writeback kept moving on every pass, recorded as a lower bound that the next read corrects rather than as a gap |

A node with `node.ceph` also reads its kernel's RBD mappings at every scrape, with the same could-not-tell rule (`billet_scrape_up{source="rbd"}`). A node without `node.ceph` reports none.

| Metric | What it is |
|---|---|
| `billet_node_egress_foreign_rules_refusals_total` | guests' network attaches this node refused because the interface it was given carries rules an earlier process left that this node keeps no record of, on a device that is there or could not be told: perhaps another deployment's running guest ([ADR-049](../reference/decisions/adr-049-one-egress-owner.md)). `billet check` names each. Reported from the start at zero by every node that serves metrics; only a Firecracker node's can rise |
| `billet_node_rbd_mappings{state}` | this host's kernel mappings of images in the site's pools, by what accounts for each: `root_disk` (a guest's root disk, which its microVM holds), `generation` (a read-only check of a cache generation), `session` (a cache volume a cache session on this node names), `recent` (a cache volume named less than six hours ago, whose custody record may not be written yet), `unaccounted` (a cache volume named longer ago that no cache session on this node names, held by no job of this node's; on a host that runs a second node identity, that one's volumes count here too), and `other` (anything else in those pools, such as a map an interrupted `billet images pull` left). The node's eviction pass, at start and every six hours, unmaps without force each `unaccounted` mapping that an earlier pass in the same process also found unaccounted, at least an hour before, and whose volume records this node as the one that mapped it, unless the kernel holds it open; a count that stays above zero is a mapping something on the host still has open, named in the node's `kept kernel mappings` warning |
| `billet_node_root_pool_fill_ratio{part}` | how full this node's root pool is, as a fraction, of its `data` and its `metadata` ([ADR-033](../reference/decisions/adr-033-root-disks-on-a-local-thin-pool.md)); past `node.firecracker.root_pool.fill_limit_percent` the node makes new root disks in the site's store instead. Absent on a node without a root pool, and absent with `billet_scrape_up{source="rootpool"}` 0 when the pool's status cannot be read |
| `billet_node_root_disk_fallbacks{reason}` | how many root disks this node has made in the site's store because its root pool could not take them, since the last one the pool took (#707), labelled with the last reason: `unavailable` (the pool could not be proved and activated at the node's start, and is asked for again at the first sweep at least five minutes after the last try), `full` (past its fill limit, out of space, read-only, asking for a check, failed, or with less free data than the root disk) or `unreadable` (its fill could not be read); read from `<node.state_dir>/root-pool-fallback.json`, absent while the pool takes every launch, and absent with `billet_scrape_up{source="rootdisk"}` 0 when the record cannot be read |
| `billet_node_root_disk_fallback_since_seconds` | when the first of those root disks was made, in Unix seconds; absent while the pool takes every launch |
| `billet_node_root_pool_state{state}` | 1 while this node's root pool is `out_of_space` (its guests' writes fail), `read_only` (its metadata may not hold a change), `needs_check` (it asks for `thin_check`) or `failed` (the kernel failed it; the fill ratio is then absent, since a failed pool reports no counters), 0 otherwise; read with `dmsetup status --noflush`, which commits nothing, and absent when the pool's status cannot be read |

Every node also reads each NVMe drive of its host through smartctl, from the drive's own health log, at most once a minute (#707): a node's root pool is a consumer drive replaced on its wear, and no Ceph list names it. `smartctl` comes from the host role's `smartmontools` and needs the node's root. A host with no NVMe controller (a Mac) reports none of these, and a host whose controllers cannot be listed reports none, with `billet_scrape_up{source="drivewear"}` 0. Each drive is labelled as Ceph names a device, its model with spaces made underscores and its serial, so a drive here and in `ceph device ls` is one name.

| Metric | What it is |
|---|---|
| `billet_node_drive_readable{drive}` | 1 for each NVMe drive whose health log smartctl read whole, 0 for one it could not (smartctl missing, a device it could not open, or an answer that is not its whole JSON); a controller whose identity could not be read is labelled by its kernel name (`nvme0`); the families below are absent for a drive at 0, and a drive two controllers reach is one drive, read if either read it |
| `billet_node_drive_wear_ratio{drive}` | how much of its rated endurance the drive says it has used, its health log's percentage used over 100; it may pass 1, and `billet check` calls a drive due for replacement at 0.8, the default at which the host role's health alert mails (`billet_ceph_wear_alert_percent`) |
| `billet_node_drive_written_bytes{drive}` | the bytes the host has written to the drive, from its health log's data units of 512,000 bytes |
| `billet_node_drive_critical_warning{drive}` | the drive's critical warning bits, 0 for none; bit 1 (0x02) is its temperature, which passes, and any other bit is the drive saying it is failing, which fails `billet check` on a root pool's drive |

A node with `node.cache` whose store stands between a job and its start says whether its jobs are skipping it, read from the breaker at every scrape. It is absent on a node with no cache service.

| Metric | What it is |
|---|---|
| `billet_cache_breaker_open{store}` | 1 while this node's jobs start cold and its caches answer a miss because `store` (`ceph` or `ebs-s3`) stopped answering, and 0 while they ask it, on probation included ([When a store stops answering](build-caches.md#when-a-store-stops-answering)) |

A node with `node.cache` counts what its Git proxy does ([ADR-018](../reference/decisions/adr-018-git-proxy-answers-as-github.md)), told by the proxy as it happens; every label value is reported from the start at zero, and one billet does not know is counted under `other`.

| Metric | What it is |
|---|---|
| `billet_node_git_requests_total{route,reason,status}` | Git requests the proxy answered: `route` is `mirror`, `github` (forwarded) or `refused`; `reason` says why (`served` from the mirror, or the cause of a forward, such as `no_mirror`, `mirror_lacks_object`, `mirror_unavailable`, `no_repository_id` or `github_unreachable`); `status` is the class of the status answered (`2xx` to `5xx`, `none` for a request that ended first). A share of `github` that does not fall after a burst of new pushes is a mirror that is not keeping up |
| `billet_node_git_request_seconds{route}` | how long each request took, by route (a histogram) |
| `billet_node_git_refreshes_total{outcome}` | refreshes of a mirror by how each ended: `ok`, `unverified` (GitHub did not name the same repository after the fetch, so the mirror is replaced), `too_large`, `busy` (no fetch slot), `disk_full`, `closed` or `failed` |
| `billet_node_git_refresh_seconds` | how long each refresh took (a histogram) |
| `billet_node_git_repository_lookups_total{outcome}` | questions to GitHub's API about which repository a name is, one with every advertisement and after every refresh: `ok`, `refused`, `rate_limited` or `failed`; anything but `ok` sends that request to GitHub, so a rising `rate_limited` is the proxy spending the jobs' API budget |
| `billet_node_git_maintenance_total{kind,outcome}` | passes keeping a mirror in few packs, run after a refresh: `kind` is `full` (the daily repack into one pack with a bitmap, removing nothing), `prune` (the weekly pass, when a refresh runs, that removes what a pass found unreachable at least fourteen days before, with the mirror to itself) or `geometric` (merging small packs once a mirror holds eight); `outcome` is `ok`, `busy` (fetches being served kept the mirror), `disk_full` (no room for a second copy of the mirror), `closed` or `failed`. A job whose refs moved while its mirror was maintained, past what it waits, and every request while a mirror is pruned, is counted in `billet_node_git_requests_total` under `reason="mirror_maintaining"` |
| `billet_node_git_maintenance_seconds{kind}` | how long each pass took (a histogram) |

A node with `node.power` counts what its idle power policy does to the host's CPU ceiling, told by the policy as it happens; a node that restores an earlier process's cap at its start counts that restore too. Without either it reports zeros and no latency.

| Metric | What it is |
|---|---|
| `billet_node_power_changes_total{transition,outcome}` | changes the idle power policy (`node.power`) made to this host's CPU ceiling: `transition` is `cap` (a node idle for `idle_after`) or `restore` (before a launch, when the node became busy otherwise, at its start from an earlier process's record, or at its stop); `outcome` is `ok` or `failed`. Each is reported from the start at zero, and one that wrote nothing is not counted. A `failed` restore is retried every 5 s until one is `ok`, so a rising count with no `ok` after it is a host left capped |
| `billet_node_power_last_launch_restore_seconds` | how long the latest restore before a launch took, from the launch asking for it to every value read back; absent until a launch has restored a cap |

## Reaching it from another host

The endpoint has no authentication, and what it reports is the deployment's own business. So `listen` must be a literal loopback address, `127.0.0.1` or `[::1]`, unless `allow_remote: true` is set beside it. A name such as `localhost` is not accepted on its own, because the bind would resolve it again and a resolver could map it to another interface:

```yaml
server:
  metrics:
    listen: 10.0.0.4:9180
    allow_remote: true
```

Set it only on a network where whoever can reach that port may read the fleet's state. A metrics address may not share a socket with any other listener in the file: `server.listen`, `server.bootstrap_listen`, `node.cache.listen` or the other role's metrics endpoint. A wildcard counts as every address on its port, and the comparison is of the socket rather than the spelling: `[::ffff:127.0.0.1]:7717` is `127.0.0.1:7717`, and port `07717` is `7717`.

## The profiler

`pprof: true` also serves Go's profiler under `/debug/pprof/` on the same endpoint:

```yaml
node:
  metrics:
    listen: 127.0.0.1:9181
    pprof: true
```

```bash
go tool pprof http://127.0.0.1:9181/debug/pprof/heap
curl -o trace.out 'http://127.0.0.1:9181/debug/pprof/trace?seconds=5'
```

A heap or goroutine profile carries whatever memory held when it was taken, a credential included. So `pprof` is refused on any `listen` that is not a literal loopback address, with or without `allow_remote`. Leave it off unless you are diagnosing something.

## The flight recorder

A stall is usually over by the time anyone looks, and what was holding it is gone with it. With `flight_recorder: true` the controller keeps the last two minutes of its Go execution trace in memory and writes them to a file when one of two things has already gone wrong:

```yaml
server:
  # ...
  flight_recorder: true
```

| Reason | When |
|---|---|
| `heartbeat-overrun` | a tier's heartbeat pass, which renews every lease the tier holds, is still running when the next pass is due. The file is written while the pass is stuck, so it shows what the pass is waiting for |
| `leadership-lost` | the ledger refused a write because another controller took the deployment; written before the process stops |

A file lands in `flight-recorder/` under the identity directory, named for the time and the reason (`flight-20261008T150405.123Z-heartbeat-overrun.trace`), readable by the service account alone. Each reason is written at most once every ten minutes, so a stall that repeats every pass leaves one file rather than one a pass, and the four newest files are kept. The window aims at 32 MiB, which the runtime treats as a target rather than a limit and may meet by keeping less than two minutes, so allow for four files of about that size, and one more being written. Only the controller records; a standby starts recording once it takes the claim.

```bash
go tool trace /var/lib/billet/flight-recorder/flight-20261008T150405.123Z-heartbeat-overrun.trace
```

A trace holds what each goroutine did and where, with its stacks, and nothing of the process's memory. The runtime's tracer costs CPU for as long as it records, and the window holds about that much memory, which is why it is off unless asked for. A snapshot still being written when the controller stops is waited for ten seconds and then left unfinished, so a slow disk never holds the claim from a successor.

## A scrape configuration

```yaml
scrape_configs:
  - job_name: billet
    static_configs:
      - targets: ['127.0.0.1:9180']
        labels: {role: server}
      - targets: ['127.0.0.1:9181']
        labels: {role: node}
```
