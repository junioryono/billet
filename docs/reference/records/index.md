# Acceptance records

What ran for real, when, and what it found. These are the evidence behind [What is proven](../status.md); every claim in them names a date, an account or a host.

```{toctree}
:maxdepth: 1

aws-acceptance
site-acceptance
restore-rehearsal
host-rehearsals
stale-rollout-downgrade
shared-uplink
cache-parity
ledger-write-budget
workspace-snapshots
sealing-kms
workspace-secrets
workspace-checkout
workspace-clone
snapshot-start
shared-node-queue-wait
ci-capacity
job-logs
job-attach
sign-in
ssh-attach
browser-engine
browser-sessions
browser-contexts
browser-keepalive
assignment-protocol
guest-release-removal
job-reruns
cpu-placement
virtualization-cost
known-answer-tart
image-store-wait
docker-published-ports
untrusted-fork-tart
untrusted-fork-ec2
ec2-cache-probes
idle-control-plane
runtime-predictions
replay-policies
kept-assignments
target-weights
egress-allowlist
bare-metal-hosts
pool-release-energy
job-statistics
cache-breaker
docker-builder
credential-homes
workspaces-app
docker-toolset-image
```

| Record | Covers |
|---|---|
| [AWS acceptance](aws-acceptance.md) | cold end-to-end jobs on EC2 from a private repository, the `billet acceptance` command that turned the hand procedure into one, spot interruption, same-label failover, and what the CodeBuild API actually does |
| [EC2 cache probes](ec2-cache-probes.md) | what chose where an EC2 node keeps a cache's bytes: a store volume per archive against whole objects in S3 against GitHub's own store, from one host in one VPC |
| [Site acceptance](site-acceptance.md) | the site boundary proved on real hosts: three nodes, two sites, one deployment, and the two defects only a real AWS could show |
| [Restore rehearsal](restore-rehearsal.md) | why the two CI rehearsal legs exist, what each proves that the other cannot, and what neither proves |
| [Host rehearsals](host-rehearsals.md) | the rollout, recover, CA rotation and promotion rehearsals on packaged hosts under real systemd, what the first run found, and what has and has not run |
| [Shared uplink](shared-uplink.md) | what a day of failing fetches from the reference deployment's guests turned out to be: a mirror outage measured from two networks (the site and AWS), a compute host behind a residential gateway, and what billet changed so a job depends on less of either |
| [Cache parity](cache-parity.md) | what each cache costs without billet on the reference deployment, what git and GitHub measurably do that the Git proxy's design rests on, and what is still to be measured once the caches are deployed |
| [The stale rollout that downgraded a control plane](stale-rollout-downgrade.md) | the day a real control plane was moved backwards by its own updater: the three defects that had to line up, what each guard should have said, and what an operator does to a host left that way |
| [The ledger's write budget](ledger-write-budget.md) | what a renewal, a purchase and a placement cost against the ledger's one writer slot on both engines, on a laptop and then at the target fleet on server hardware with SQLite and a PostgreSQL on its own machine, each on network block storage and on NVMe; why a listener renews its leases in one commit a pass, and how placement stopped growing with the fleet squared |
| [A sealing key held in AWS KMS](sealing-kms.md) | what billet's sealing did with a key-encryption key held in AWS KMS, under a role granted only Encrypt, Decrypt and GenerateDataKey on one key: the commands, a denied fourth action, the encryption context KMS accepts, a rotation out to a key file and back, and a backup from before a shred opening nothing once the key's deletion was pending |
| [A workspace's checkout](workspace-checkout.md) | what reading a workspace's checkout and a removal bound to it did on a real ext4 and a real Firecracker host: git under FIFREEZE, a write blocked uninterruptibly until the thaw, and the read, the pause and the stop each measured, which sized the freeze's bounds (#1039) |
| [Workspace secrets](workspace-secrets.md) | what GitHub answered the workspaces App's `metadata: read` token for the proof of who may declare a workspace secret: a repository's admin proved by the collaborator-permission endpoint, and an organisation's by nothing the App holds |
| [A new workspace's clone](workspace-clone.md) | a create's clone of its repository on a real Firecracker host: a branch cloned in the guest at the head GitHub names, and a missing ref refused for it while its workspace ran on |
| [Workspace snapshots](workspace-snapshots.md) | what Firecracker did when one warm guest was snapshotted and restored many times: millisecond restores, per-fork memory, VMGenID driver binding, differing kernel random samples and duplicated userspace RNG state, MMDS and logging order, clone networking, vsock and the clock across a snapshot, and the memory file under the jailer |
| [Starting a runner from a snapshot](snapshot-start.md) | real GitHub jobs run from guests booted cold and from forks of a golden captured with its runner waiting for a registration, on the reference node beside production on 2026-11-14: a restored guest having its runner's registration a median 0.76 s after billet was asked against 6.5 s cold, GitHub starting the job 5 s sooner, and the restored VMM holding 310 MiB PSS at that point against 651 MiB, 250 MiB of it file-backed |
| [Queue wait on a shared node](shared-node-queue-wait.md) | why an organization's jobs waited up to 55 minutes on 2026-10-16: a node full by memory at 120 of its 180 vCPU, a workload that tripled beside billet's own CI, the admission order and each tier's own backlog at GitHub, and what the cold lint runs and the uplink showed |
| [CI capacity](ci-capacity.md) | what a pull request's CI reserves on the fleet it shares, what each host-lifecycle group uses measured from its own `/proc`, the move of every group to 2 vCPU and what it frees, and the options for a shorter Go verdict compared on those numbers (#237) |
| [Job logs](job-logs.md) | what the runner writes for a job's log and when it goes, whether a line is masked before it is written, and what the index measured |
| [Signing in](sign-in.md) | what GitHub answers a sign-in App's user token about the repositories a member may see, PKCE, refresh, revocation and re-approval, and what creating and installing a sign-in App takes (2026-11-29); a non-member not yet measured |
| [Attaching to a job](job-attach.md) | a terminal in a real microVM during a job and after its runner exited (2026-11-05), and a failed job's VM held, attached to, released, kept across a restart and destroyed 15.4 s after its bound, through the whole stack (2026-11-07); and the same through the real `billet server` and real GitHub jobs on SQLite and PostgreSQL, including a drain that waited for a hold and one that cut it, and, on #794's branch, two restarts whose held VMs were destroyed about 24 s after their bounds while GitHub still refused the new session (2026-11-07) |
| [Attaching over SSH](ssh-attach.md) | what GitHub answered on 2026-11-30 to the reads an SSH attach decides from, through billet's client for an App holding billet's runner permissions: a run attempt's triggering user with `actions: read`, a collaborator's permission with `metadata: read` alone and `none` with a 200 for an outsider, the keys page's shapes; and what the SSH library binds an identity to |
| [The browser engine](browser-engine.md) | what Google Chrome 158 did in a guest-like container on 2026-12-01: its DevTools port and pipe, its headless product and user agent, the narrowest window it makes, a compact page by emulation, Xvfb's socket, a screencast, why the focused field is polled; what a sign-in leaves in a profile and what restores from the allowlisted files on another host, with and without the policy; and what the engine's real tests prove on every run |
| [Browser sessions](browser-sessions.md) | an application's browser session in a real Firecracker guest on ubuntu-01, 2026-12-01: the restore, the engine and Chrome's start timed to a usable CDP endpoint, what the guest reported as its own, a page from the network through the session's namespace; on 2026-12-02 the same session driven through the edge by Playwright with an application's key, typed into through a live view held four minutes, with the host's rules read before and after; and the three faults the measurement found first: Chrome's path on a billet image, the CDP proxy over vsock, and the barrier's bound on snapd under load |
| [Browser contexts](browser-contexts.md) | a browser context's save and restore in real Firecracker guests on ubuntu-01, 2026-12-02: a sign-in (a cookie and localStorage) saved by one session's engine and present in the next fork, started from its pack with the pinned identity whole; the save, the pack's size and the restore timed; and which tests prove the control plane's half |
| [Context keep-alive](browser-keepalive.md) | what a real Chrome 158 answered to the engine's signed-in probe on 2026-12-05: a site's redirect to its sign-in form read signed out, a sign-in read signed in, a late render waited for, a page showing both or neither run to its bound and answered unknown, a selector the browser refuses told apart; and which tests prove the control plane's half |
| [What GitHub.com does with an assignment](assignment-protocol.md) | the protocol facts the steady advertisement rests on, measured 2026-10-21: how long an unrun assignment is kept (cancelled twice after about five minutes, then held at least 80 minutes), what the advertised ceiling counts, that lowering it to zero did not revoke fresh assignments early, how fast capacity is used, what a cancellation looks like, what a new session restores, and how many sessions one installation holds; and, measured on 2026-11-30 and 2026-12-02 (#950), that a new runner takes the oldest assignment waiting, that an assignment's five minutes run through a session's close, its abandonment and the scale set's deletion, and that a runner started up to 4m31s after an assignment still took it |
| [Removing the guest releases published before #584](guest-release-removal.md) | the 19 `guest-*` releases removed on 2026-10-22 because they carried components billet may not redistribute and no corresponding source, the release that replaced them, and what that does to a deployment |
| [CPU placement and idle power](cpu-placement.md) | what pinning microVMs to host cpus (`compact`, `spread`, `packed`) and capping the cpu while idle did to run time and power on the reference node on 2026-10-23, in three drained sessions with the wall meter beside RAPL: compact slower than spread on every load spread could hold, but using less energy on a memory-bound load at half the threads; sharing a CCD's L3 costing little and idle CCDs showing no energy saving; no cpu ceiling showing an idle saving; boost off saving energy under compact and costing it under spread; `node.power` restoring a launch's ceiling in about 20 ms; and billet's energy attribution at a mean 0.89 of the package's energy above idle, the shortfall tracking the host's own CPU |
| [What the microVM costs](virtualization-cost.md) | two CI workloads in billet's Firecracker microVMs, in Docker containers and as plain processes under the same cpus and memory, on the drained reference node on 2026-11-14 with the wall meter: on a short compile the microVM took about twice as long, its boot and shutdown inside its interval; on a memory-stalled copy it used 2.4% more CPU than the process, with the energy difference within the baseline's uncertainty; and the VMM held the guest's page cache in host memory |
| [The known-answer kit on Tart](known-answer-tart.md) | the measurement-validation kit's five runs on an arm64 Linux guest under Tart on the reference Mac on 2026-11-15: an overall FAIL: CPU and network passing every run and disk every run it saw whole, `O_DIRECT` writes ended by an fsync reaching macOS's counter within the job, two windows the sampler did not see whole, and the memory peak a mean of 527 MiB beyond the load every run, failing the Firecracker-set tolerance by 1.4% to 2.0% |
| [How long a guest waits for its Docker image store](image-store-wait.md) | what the reference deployment's ledger and node journal showed on 2026-10-24 about a guest's wait for its image store before its runner starts: no runner handed a job anywhere near the old 780-second bound, the slow ones all stores whose acquisition ran into Ceph's trouble at the three-minute bound and were still handed their jobs, and the four-minute bound on the whole request that the guest now waits just past, with a failed attach kept in custody until the compute is gone (#320) |
| [Docker's published ports, with and without the userland proxy](docker-published-ports.md) | what turning Docker's userland proxy off did on a billet EC2 guest on 2026-10-25: the published port nearly as fast as the container's own address (select-only up 53%), and `localhost` broken for Node 18 and `[::1]` for every client, so billet's images keep the proxy, which GitHub's runner image template also leaves at Docker's default (#163) |
| [An untrusted fork pull request on Tart](untrusted-fork-tart.md) | a fork's pull request run twice on an untrusted Tart tier on a development Mac on 2026-10-25 (a Linux arm64 guest): softnet with `@host` kept it from the LAN's router and another LAN host, both of which answered the Mac, while the internet worked; a VM booted with billet's flags reached neither of the Mac's own addresses where a listener answered a VM on tart's NAT, no cache and no billet authority reached it, and the outside evidence agreed; plus the two defects only the real run found, an isolated launch that did not wait for the guest agent and a cleanup that killed `tart delete` part-way (#23) |
| [An untrusted fork pull request on EC2](untrusted-fork-ec2.md) | a fork's pull request run on an untrusted EC2 tier in the CI account on 2026-10-25: the untrusted security group and no instance profile seen from inside the job and from outside it, no interception, and the pool's own image store published by default-branch jobs, read by the fork and never published from it, proved by a tag each job wrote; and on 2026-11-04, on an AMI built from GitHub's template, the same proof for sticky disks: read warm by the fork, its own key cold again on its re-run, and what it wrote to the default branch's disk absent from that re-run and from the next default-branch job (#23) |
| [What an idle control plane costs](idle-control-plane.md) | fifty idle control planes on one host, measured 2026-11-04: memory, CPU, connections to PostgreSQL and what a limit does to them, and what a restart waits for on real GitHub |
| [Runtime predictions](runtime-predictions.md) | how well a job's runtime is predicted from the deployment's own history, measured on the reference deployment's fortnight to 2026-10-25: 30,253 jobs graded as an hourly-refreshing controller would have predicted them, 78% within 2x and 99.4% from the job's own runs, the wide shapes best (84 to 96% within 2x), the 2 vCPU tiers close in seconds and loose in ratio, and what the record does not grade |
| [Admission orders on replay](replay-policies.md) | `fair`, `fill` and `hold` replayed through billet's real scheduler: on a whole-host shape beside smaller ones over four seeds, `hold` beating `fair` on every smaller shape (8 vCPU p99 40m to 1h38m against 2h26m to 6h37m) and `fill` on the widest (49m to 1h03m against 1h46m to 3h27m); on the reference deployment's own week of 19,757 jobs, `hold` cutting the 2 and 4 vCPU p99 to about 12 minutes and leaving the 16 vCPU p99 at 1h43m, between `fair`'s 11m and `fill`'s 3h59m. |
| [Keeping assignments, on replay](kept-assignments.md) | the reference deployment's week of 16,102 jobs replayed on 2026-12-02 with GitHub's pickup deadline modelled, before and after billet kept an assignment it could not back yet and bought for it before the deadline (ADR-048): a fifth less waiting, 1,071 jobs cancelled twice down to 718, and the 16 vCPU tier's p99 up from 13m19s to 21m7s |
| [Weights between targets](target-weights.md) | `targets[].weight` replayed through billet's real scheduler on 2026-11-04: two saturating targets at 2:1 holding 64% to 66% of the contested vCPU (1.83:1 on 16 slots, 1.94:1 on 64, the gap the size of a lease), about 1:1 with no weight, an idle target's rival holding the whole fleet, and the two starvations a replay of equal shapes could not show |
| [Admission orders on replay](replay-policies.md) | `fair` against `fill` replayed through billet's real scheduler: on a whole-host shape beside smaller ones, `fill` starving the 32 vCPU jobs (p99 1h46m against 28m) and `fair` making every smaller shape wait behind them (8 vCPU p99 5h12m against 19m), and on the reference deployment's own week of 19,757 jobs, `fill` making the 16 vCPU jobs wait (p99 3h59m against 11m) and `fair` the 8 vCPU ones (p99 2h30m against 56m). |
| [The egress allowlist](egress-allowlist.md) | a tier's allowlist in a real Firecracker guest: an allowed name connects, any other name, a hard-coded address, an outside resolver and IPv6 are refused and recorded by the host; and the kernel's behaviour behind each rule, including the frame a bridge's hooks never see, on kernels 7.0 and 6.8 |
| [The pool's release, priced in idle energy](pool-release-energy.md) | a synthetic work week replayed through the pool's real scaler on 2026-11-14, under the replay's release assumptions: releasing a host idle past `idle_after` removed 94 to 98% of the idle host-hours a kept pool pays for (about 42 to 68 kWh a week at the reference EPYC's 149.9 W idle draw), at a p99 queue wait about two to three minutes longer with a 3-minute lead time and about one lead time longer with a 15-minute one; 20 minutes the value to start from |
| [Pool hosts: bare metal and nested virtualisation](bare-metal-hosts.md) | on 2026-12-05 (#1030), EC2's nested-virtualisation types: `/dev/kvm` only when a launch asks for it, a guest's boot and a capture and restore on each probed type, what each type's host holds for itself, a CI job and a browser session's start against the same CPU on metal, and the sized pool's burst on replay; before that, what rented bare metal measured on 2026-11-05: four AWS metal types from the launch call to a running script in 21 to 47 s, which of them fit a 4 GiB per vCPU pool with local NVMe, their NVMe throughput and single-thread speed alone and under full load; and phoenixNAP's catalogue, stock per location, a new account's one-server quota and the order its API refused (#553) |
| [Reading the ledger back](job-statistics.md) | `billet jobs stats`, `billet jobs rightsize` and `billet migrate workflows` against the reference deployment's week and GitHub's record of it: 78 of billet's own jobs agreeing with GitHub, what a re-run of failed jobs records under each attempt, why a recommendation reads the job's own window and its VM's memory rather than the usage summary, two jobs recomputed by hand, and GitHub's hosted labels on 2026-11-03 |
| [A store that stops answering](cache-breaker.md) | the store breaker's deadlines, and a real Ceph site with its cache index's lock held, its cache pool's OSDs stopped and its monitors out of reach |
| [What a Docker build's cache saves](docker-builder.md) | the persistent builder against a registry cache, `type=gha` and none, for four projects and four kinds of change on 2026-11-05; two Dockerfiles on one key; attach time against the state's size; and what the Docker image store saves a job using a 6 GB image (#542) |
| [Credential homes](credential-homes.md) | what a workspace owner's credential home rests on, on throwaway Ceph 19.2.3 and 20.2.0 clusters on 2026-11-30: what `fs subvolume authorize` writes and that a provisioning identity confined to the volumes module cannot widen it, guest root holding one owner's key refused another's home through the filesystem and through objects, a subvolume quota that raw writes pass and a pool quota that catches them late, the storage mark reaching the guard's filter hooks, and `PATCH /mmds` merging on Firecracker v1.16.1; and, on 2026-12-02, one home used by Claude Code and Codex from two Firecracker guests at 20 to 200 ms round trip (each agent's refresh lock, under contention against a stand-in, real concurrent Claude refreshes, cold start and what it waits on, a turn's cost, two writers, appends, one VM's cleanup beside another's session, and a 330 s link cut with and without `recover_session=clean`) |
| [The workspaces App](workspaces-app.md) | what a workspaces App's proof and tokens rest on, against api.github.com on 2026-11-30: that `metadata: read` alone answers the user, repository and collaborator-permission reads, that a stranger on a private repository is answered `permission: none` rather than 404, and that a revoked installation token answers 401 |
| [A Docker tier on billet's guest image](docker-toolset-image.md) | what a Docker node making its runner container from billet's signed guest image measured on 2026-11-30: the pull's phases, time and peak disk, `docker import` against `docker load`, what the container keeps (capabilities, the runner account, the tool cache), docker's `--change` grammar, `--pull never` of a missing image, and a workflow written for `ubuntu-24.04` passing on GitHub's runner and on the tier |
