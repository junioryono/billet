# Reading the ledger back: job statistics, tier recommendations and workflow rewrites

What `billet jobs stats` (#535), `billet jobs rightsize` (#539) and `billet migrate workflows` (#538) were checked against before they shipped, and what that checking changed. Unless a line says otherwise, every reference-deployment number here was read on 2026-11-04 from a read-only copy of the reference control plane's SQLite ledger. The copy was taken with SQLite's online backup from a connection opened `mode=ro`, so the live ledger was never migrated or written, and the branch's binary was run against the copy on the shared Linux test host. That deployment's node is `ubuntu-01`. It serves billet's own CI (`junioryono/billet`, which is public) and an organization's repositories, which this record does not name. GitHub's side was read with `gh api` from its REST record of the same runs.

## A week of jobs, checked against GitHub

The copy held 7,277 jobs assigned in the seven days before it, 7,214 of which GitHub started: 6,900 succeeded, 295 failed, 1 was canceled and 18 had no result recorded. Every row had its repository, workflow, job name and run. 50 had no GitHub queue time, and 19 had a usage report that was missing (7,195 of 7,214 had one). `billet jobs stats --since 7d` read the whole deployment's week in 3.4 seconds.

Billet's own CI, `--repo junioryono/billet`, for 2026-10-28 07:40 to 2026-11-04 07:40 UTC: 78 jobs in 8 runs, all succeeded, duration p50 655 s, p90 825 s and p99 9,301 s (a guest image build), queue wait p99 1,390 s, 70.8 vCPU-hours, 406 kJ of active package energy over 77 jobs with one not measured, and no bought shape. Each of the 78 rows was found in its run's REST job list by its runner's name, `billet-<lease>`, which is how the control plane finds it:

| Check | Agreed |
|---|---|
| GitHub's conclusion against the ledger's result (`success` as `succeeded`) | 78 of 78 |
| GitHub's job name against the ledger's | 78 of 78 |
| Attempt, from GitHub's record | all 78 were attempt 1 |

The ledger's duration runs from billet's record of the start to its record of GitHub's result, both on billet's clock, and GitHub's from its `started_at` to its `completed_at`. Billet's ran shorter by 18.7 s at the median of the 78, and the difference ranged from 120 s shorter to 278 s longer (p90 55 s longer). It is the delivery of the two messages: billet records a start when it handles JobStarted and a result when it handles JobCompleted, either of which can arrive late. The report says which clock its duration is on.

On the tiers, the 16 vCPU pool ran 258 jobs against 523 the week before, at 88.3% succeeded (+11.6 points) with p50 9 m 17 s against 22 m 13 s, and the 8 vCPU pool 612 against 1,044. The week before also held the canceled runs of the 2026-10-25 CI queue, which the 16.3% and 13.3% canceled rates there show.

## Flakes need the run attempt, and GitHub's record of a re-run

No scale-set message carries a run's attempt, so the queue-time sweep records it in migration 71's `run_attempt` from the same REST read of a run that gives it the queue time, keeping the lowest attempt a runner's name is listed under. The reference ledger predates migration 71, so its week shows `flaky not recorded (attempt recorded for 0 of 258 jobs)` and so on per group, never a rate of zero.

To check the judgment on real re-runs, the copy was written with the attempts GitHub's REST record gave for six of billet's own runs from 2026-10-21 to 25 that had been re-run (nineteen more could not be read, answering HTTP 502 that day). `billet jobs stats --since 14d --by job --repo junioryono/billet` then judged 10 job runs, all failed and then passed, which is what the six were chosen for: `ci.yml` `test` 4 of 4, `ci.yml` `Verify All Checks Passed` 4 of 4, and `guest-image.yml` `Build and check` 2 of 2.

The same read found what a re-run of failed jobs does to the passed ones. GitHub lists each one again under the new attempt with the same runner, a new id, the same `started_at` and `completed_at`, and a `created_at` of when the re-run was asked for. Run 39813415826's job on one runner is listed as attempt 2, created 17:09:06, and as attempt 3, created 20:03:23, both started 17:22:38; run 40218475152 lists four such pairs. A runner therefore names one job only together with the lowest attempt it is listed under, which is the one that ran it, and that entry's `created_at` is the job's queue time. The sweep's read keeps that entry and drops the copies. It drops a name the attempts cannot separate entirely.

The sweep's read itself was run against GitHub on 2026-11-05 through billet's own client with the test organization's App. The test organization's private jobs repository's `queue` workflow was dispatched on `ubuntu-latest` as run 42126907753, then re-run whole. `RunJobRecords` read runner `GitHub Actions 1000000006` as attempt 1, queued 23:05:44, and `GitHub Actions 1000000007` as attempt 2, queued 23:06:04, which is what `gh api` lists for the run.

## What a recommendation can read

The first `billet jobs rightsize` read the usage summary, and on the reference week it recommended `larger` for 39 of the 43 jobs with ten runs, 30 of them for memory. Both of its figures were wrong for this, and a probe over the 4,262 runs of the 72 hours whose per-sample detail the copy still held measured why:

- **The summary's window is the lease's life, not the job's.** A pooled runner can stand idle for hours before GitHub gives it a job, and the usage window ran from 1.09 times the job's duration at p10 to 1.61 at the median and 41.5 at p90, up to about 1,600. CPU time over the window understates a job's busy fraction, and CPU time over the job's duration overstates it, past 1,000 for one job. The host's per-sample series, integrated over the job's own window from its start to its result, covered at least 97% of the run for every job's median, so a run is measured from its series.
- **The host's memory peak counts what is not the job's.** It is the cgroup's `memory.peak`, which holds the page cache and the VMM. At p95 it read from 50% to 284% of the job's charged memory across the 43 jobs, 24 of them over 100%, and no job of the 7,360 in the copy's week was OOM killed. The job's own VM's highest MemTotal less MemAvailable over its MemTotal ran from 12% to 61% for the same jobs, with its MemTotal 96% to 98% of the charged memory. Host memory pressure stalled under 0.2% of every job's life.

So a recommendation reads CPU from the host's series over the job's window, and memory from the job's own VM, from a report the node kept whole. The report is labelled as the VM's own unverified figure, and the job runs as root there and could change it; it only advises, and the operator applies it. The host's peak is printed beside it and decides only that a job stayed small. Tart and macOS guests send no VM report, so they get `smaller` only when even the host's peak is small.

Over 2026-10-28 07:40 to 2026-11-04 07:40, the copy's 67 jobs came to 30 `keep`, 7 `larger`, 6 `smaller` and 24 with no recommendation, every one of those under the 10 measured runs it needs. 19 were high confidence, 17 medium and 7 low. The seven `larger` are 1 vCPU jobs CPU-bound at 89% to 101% busy at p90, each to the 2 vCPU tier. Of the six `smaller`, one 2 vCPU job at 12% busy and 17% memory goes to the 1 vCPU tier, and five 1 vCPU jobs at 23% to 29% busy have no smaller tier, which the report says. Reading each measured run's series and VM report took 94 seconds.

Two jobs were recomputed by hand through another path: `billet jobs show --json --window <start>,<result>` for each of their runs, the busy fraction from its window's CPU and the VM's memory from the report it prints, with the percentiles taken by hand.

| Job | Recommendation | By hand | The report |
|---|---|---|---|
| a 2 vCPU job | `smaller`, to the 1 vCPU tier | 20 runs, busy p90 12.44%, VM memory p95 16.7% over 20 | 20 runs, busy p90 12.21%, VM memory p95 16.7% over 20 |
| a 1 vCPU job | `larger`, to the 2 vCPU tier | 36 runs, busy p90 101.32%, VM memory p95 27.1% over 36 | 36 runs, busy p90 101.32%, VM memory p95 27.1% over 36 |

The first job's busy fraction differs by 0.2 points because `jobs show --window` aligns a window to the second. A busy fraction over 100% on 1 vCPU is the VMM's threads, which the cgroup counts.

## Why a week did not finish, and what it takes now (#1016)

On 2026-11-30 `billet jobs rightsize --since 7d` printed nothing for over 100 seconds on the reference controller, and `--since 3d --json` under `timeout 100` ended with `begin read tx: context canceled`. The cause was measured on 2026-12-01 against a consistent copy of that controller's live ledger (988 MB, taken with SQLite's backup API), on the shared Linux test host (16 vCPU amd64, NVMe-attached EBS, 4 KiB pages) under its heavy lock, with no names read out of it. The controller itself is a t4g.small: 2 Graviton2 vCPU, 1.8 GiB of memory with about 1.25 GiB available, and gp3 storage. Read on the same day without reading any content, about 47% of the ledger was resident in its page cache.

The copy held 16,288 jobs started in the seven days. 7,780 of them, the last three days' (`server.job_detail_retention`'s 72 hours), still held a guest report, and 7,982 a series. The reports were 15 KB at the median compressed (60 KB at p90, 172 KB at most) and inflated to 248 KB of JSON at the median (1.0 MB at p90, 3.3 MB at most), 3.35 GB in all. They held 190 samples at the median (766 at p90, 2,580 at most), and most of each report was its process rows (1,900 at the median).

| Before the fix, `--since 3d` | Time |
|---|---|
| The whole run | 282 s (7,604 runs measured) |
| Each guest report decoded whole (`guestreport.Decode` through `JudgeGuest`) | 3 min 57 s of it: 17.6 ms at the median, 72 ms at p90, 244 ms at most |
| Reading every run's series and guest report, a read transaction each | 2.7 s alone, 7.3 s beside a process holding the ledger's lock |
| Decoding the series | 1.8 s |
| `JobFacts`, the window's rows | 0.1 s |

The cause was the decode: inflating, shape-checking, unmarshalling and re-marshalling every report whole to read two memory figures of each sample. An index was not missing (`EXPLAIN QUERY PLAN` shows the window read on `job_history_started_idx` and each detail row found by its primary key), and the writer was not in the way. A transaction a run cost more beside a lock holder, 216 µs a bare read transaction against 3 µs, because an operator handle that cannot take the directory lock re-verifies the schema in every transaction, but that came to about 4.6 s of the 282.

The fix reads a window's detail a page of 64 jobs to a read transaction (`ListJobDetailPage`, `alloc.JobDetails`), decodes each report's head alone (`guestreport.DecodeHead`, through `jobrecord.JudgeGuestHead`), and stops inflating at the first field after the samples. It parses the samples by hand as the encoder spells them. What it reads it holds to `Decode`'s rules: the same bounds, UTF-8 in every byte it inflates, the head before the samples byte for byte as the encoder writes it, the samples as the encoder spells them, and `validateReport` over the head; a report it cannot read that way it hands to `Decode` and answers as `Decode` does. The one way it admits a report `Decode` refuses is a fault after the samples, which it does not read. Over all 7,860 of the copy's guest report rows (7,780 with a report, 2,570,300 samples, and every verdict among them: 7,730 complete, 28 partial, 22 after a node restart, 31 with nothing accepted, 49 never contacted), the head's verdict, reason and samples equalled the whole decode's, and it took 0.91 ms a report where the whole decode took 34 ms. The head's own reader read every one of the 7,780 reports itself, without handing any to `Decode`.

| After the fix, `--since 7d` | Wall time | CPU |
|---|---|---|
| Warm page cache | 8.4 to 9.6 s | 9.7 to 11.0 s user |
| Warm, beside a process holding the ledger's lock and writing every 20 ms | 9.3 s | 10.7 s |
| Warm, two CPUs (`taskset`, on amd64) | 8.6 to 9.8 s | 9.4 to 10.6 s |
| Cold page cache, all CPUs, first version | 92 s | 12.7 s |
| Cold, two CPUs, first version | 134 s | 12.6 s |
| Cold, two CPUs, beside the writer, first version | 130 s | 13.1 s |
| Cold, two CPUs, after the first round of review | 187 s | 13.6 s |
| Cold, two CPUs, as merged but for the inflater cap below | 186, 185 and 183 s | 11.8 to 12.0 s |

The cold runs slowed over the day with the volume itself, not with the code: the same cold read of the week's `job_history` and `job_usage` rows took 14 s at first and 18 s beside the last of them, and the reads the versions make differ only in the rows outside the window's wanted runs. The warm ranges' lower ends (8.4 and 8.6 s) are the same version's. The one change after these runs caps the buffer the head's reader asks of the inflater while it reads the head, which a real head never fills.

Every run measured the same 7,634 runs, and the process peaked at about 105 MB resident. The writer beside them, a process holding the ledger's lock and writing a row every 20 ms, took 3.8 to 4.1 ms at the median and 4.2 to 5.4 ms at p99 alone. Beside the warm runs it took 3.9 and 5.0 ms, and beside the old code's warm runs 3.7 and 5.1 ms, so a warm run does not delay the control plane's writes. A cold one does, for as long as it runs: beside the cold two-CPU run its transactions took 7.8 ms at the median, 13.4 ms at p99 and 102 ms at most, because the run's scattered reads share the volume with the writer's syncs. The old code read the same pages, and more slowly.

So `billet jobs rightsize --since 7d` on a deployment of the reference one's size finishes in under 4 minutes on a cold page cache, measured at 92 to 187 s across the runs above, and in about 9 s on a warm one, saying how far it has read on stderr every 5 seconds. These were measured on the shared host, the page cache dropped for each cold run and two CPUs pinned for all but the first, and not on the controller: the two-CPU runs were pinned on amd64, not run on Graviton2. The time of the first `--since 7d` run on the reference controller itself, once a release carrying this is installed there, is recorded here then. The cold time is reading the detail, not deciding from it: about 80,000 scattered 4 KiB pages of series and guest reports, at roughly 700 a second at first and about 430 a second by the day's slowest runs. At first, cold, the guest reports alone took 95 s and the series 33 s even read in rowid order, and the week's `job_history` and `job_usage` rows that `billet jobs stats` reads took 14 s. The whole file read sequentially took 6.8 s, but the detail's pages are scattered through it, since the ledger's 11,055 free pages left by retiring detail are reused by later rows. A run that cannot finish says how far it had read and what it was doing, and writes no report. Storing each job's memory peak when its report is recorded, so the report reads small rows as `billet jobs stats` does, is #1043.

### The reference deployment's CI tiers

The copy's week, 2026-11-24 to 2026-12-01, for the nine tiers of billet's own CI target only, all `firecracker` at 4 GiB per vCPU. The memory is what each job's VM reported as its most used at p95, which the job could have changed and which only advises; "jobs judged" is those with at least 10 measured runs whose VM report was whole.

| Tier | Jobs | Measured runs | Jobs judged | VM memory at p95, GiB per vCPU (min, median, max) | Recommendations |
|---|---|---|---|---|---|
| 1 vCPU, 4 GiB | 14 | 294 | 7 | 0.49, 0.56, 1.06 | 3 `larger` (CPU-bound), 1 `smaller`, 3 `keep`, 7 none |
| 2 vCPU, 8 GiB | 64 | 1,078 | 25 | 0.36, 0.51, 0.84 | 25 `keep`, 39 none |
| 8 vCPU, 32 GiB | 28 | 562 | 14 | 0.17, 0.24, 0.87 | 12 `smaller`, 2 `keep`, 14 none |
| 16 vCPU, 64 GiB | 4 | 93 | 2 | 0.11, 0.29, 0.46 | 1 `smaller`, 1 `keep`, 2 none |
| 32, 48 and 64 vCPU | none in the week | | | | |
| The two image builders, 16 vCPU, 64 GiB | 4 | 1 | 0 | | 4 none |

No job on these tiers was OOM killed. The most any judged job's VM reported was 1.06 GiB per vCPU, on the 1 vCPU tier, so every judged job fits 2 GiB per vCPU with room. The host's peak, which counts the page cache and the VMM, ran from 0.54 to 6.79 GiB per vCPU at p95 and says nothing against that. The 32, 48 and 64 vCPU tiers and the image builders ran too little in the week to say.

## GitHub's hosted labels

`billet migrate workflows` maps a hosted label by the shape GitHub's hosted-runner reference gave on 2026-11-03: 2 vCPU and 8 GB on standard Linux, `-arm` included, in a private repository, and 4 and 16 in a public one; 1 and 5 on `ubuntu-slim`; 3 and 7 on arm64 macOS (`macos-latest`, `macos-15` and `macos-26`, and `xcode-27`, which the command reports rather than maps, since it names an Xcode and not a macOS); and 4 and 14 on `macos-15-intel` and `macos-26-intel`. `macos-13` and `macos-14` are no longer in it, and `macos-13` and older, which ran on Intel, are reported rather than mapped. The larger macOS shapes (`-large` 12 and 30 on x64, `-xlarge` 5 and 14 on arm64) need a paid plan and are documented, not measured.

On the reference deployment's tiers the mapping finds an architecture for every one: `ubuntu-2404-x64@verified` names x64 and 24.04, the Linux tart tier is arm64 because tart is, and the macOS tiers are arm64, with their versions read from `macos-tahoe` (26) and `macos-golden-gate` (27). A docker tier on `ghcr.io/actions/actions-runner:latest` names neither, so it is never chosen without `arch` or `--map`.

## What is not covered

- Flake rates on the reference deployment start with the release that carries migration 71. Its last week judged none, and only the re-runs written into the copy above were judged.
- A flake needs both attempts to have run on the same deployment, the job to have started within the day the sweep reads back, and a run of at most 200 jobs.
- A recommendation is made from the runs whose per-sample series is still kept, 72 hours by default, whatever `--since` says.
- Nothing here ran `billet migrate workflows --open-pr` against a real repository. Its tests run it against a local git repository with a bare origin and a stub `gh`.
