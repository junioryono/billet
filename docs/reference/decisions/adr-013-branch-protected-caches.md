# ADR-013: Branch-protected caches for pooled runners

Accepted, 2026-09-25. Issue #226.

## Context

A scale-set runner is a pool member: GitHub registers it, then gives it whichever job it chooses, after the runner's caches are already attached. Until this decision, trust was the only thing that gated a cache. A trusted pool published everything it wrote, and an untrusted pool discarded every write and read only the trusted baseline. The reference deployment's pools are all untrusted, because they run pull requests, so every job pulled its images again, cloned its repository again, and built from nothing. GitHub's own Actions cache serves pull requests under one rule: **a run writes its own ref, reads its own ref and then the default branch, and only the default branch writes what everyone reads.**

## Decision

**Publication is decided by the ref GitHub proves, per tier.** `tiers[].cache.publish` is one of:
- `trusted-only`: every tier's rule before this decision, and a trusted tier's default.
- `default-branch`: an untrusted tier's default when it has a repository scope.
- `off`.

Under `default-branch`, a job's writes publish only when all of the following hold:
- **The binding agrees.** The job's JobStarted binding (owner, repository, event, run) is recorded on the pool runner, and its completion carries the same identity.
- **GitHub's record agrees.** GitHub's record of the run (`GET /repos/{o}/{r}/actions/runs/{id}`, read fresh at the completion) shows:
  - the same run;
  - a head repository equal to the job's repository, so never a fork;
  - a head branch equal to the repository's default branch, read uncached;
  - an event in GitHub's writing set: `push`, `schedule`, `workflow_dispatch`, `repository_dispatch`, `delete`, `registry_package`, `page_build` (GitHub changelog, 2026-06-26).
- **The job's workflow is the run's own.** It is the run's top-level workflow, and the run calls no workflow file of the same name. A reusable workflow the run called at its own commit is proven for reading and never writes (#318).
- **The repository is the pool's scope.** It equals the tier's static repository.

Everything else, including a pull request, a tag, `pull_request_target`, any reusable workflow (#318: one called at the run's own commit cannot be told from a same-named tag at that commit), and any failure to ask, publishes nothing. One function, `server.DecideCacheAuthority`, holds the rule, and the node receives its verdict with the completion's destroy command (wire 23). The App needs `actions: read` to read the run; `billet github-app create` requests it by default.

**Reads are the pool's, in a namespace of their own.** Default-branch keys live under `<namespace>.scoped/<trust>/<owner>/<repo>/<arch>/<kind>/…`. No trusted-only key and no guest-chosen key can reach that prefix, so an untrusted pool never reads a trusted pool's generations. The namespace is the tier's static repository because caches are attached before the job is chosen. Any job of that pool reads what it published, which is GitHub's model.

**Every cache is on by default where the tier can have it**: the Docker store, sticky disks, the Actions cache, a Git mirror, Bazel and Buck2, and Go. Go test results are the exception, off by default, because caching them changes what `go test` runs. A default a tier cannot have is off, never refused.

**Publication is off the command path and journaled.** A completion records an intent. The node's cache loop publishes after the compute is gone, within 30 minutes, asking the kill switch again before the pointer moves. A crash is reconciled from the journal and never snapshots twice. Content-addressed caches (Bazel, Go) merge into the newest generation, so concurrent jobs' writes both survive.

**An older node is refused only a tier it would exceed, reads included.** A node below wire 23 ignores the cache block and applies the old rule, with the pool's pre-#226 keys. That is more than a `default-branch` tier allows, because it would read keys other repositories' jobs wrote. It is also more for a trusted pool told to publish `off` or `default-branch`, and for a cache turned off or held smaller. Those tiers wait for an upgraded host of their own, and `billet status` names them.

## Measured

- An untrusted guest reaches the node cache listener and is refused without its session bearer (HTTP 401 in under a millisecond, reference deployment, 2026-09-25).
- `url.insteadOf` drops the header `actions/checkout` scopes to `https://github.com/`, so a Git proxy reached that way never sees the job's token. After a 401, git runs the credential helper in the repository, where that header is readable (git 2.51.0, 2026-09-25). The Git proxy's credential helper is built on that.
- `upload-pack` under protocol v2 serves an object no ref reaches even with `uploadpack.allowAnySHA1InWant=false`. Under v0 it refuses the commit, but still serves a tree or a blob, because its check walks commits. The proxy serves v0 from a mirror pruned to GitHub's refs, and sends any want that is not a commit or a current ref's object to GitHub (git 2.51.0, 2026-09-25). Superseded by [ADR-018](adr-018-git-proxy-answers-as-github.md): GitHub serves an object no ref reaches by its name (2026-10-21), so the proxy now serves any object a repository's mirror holds to a job GitHub authorised for it.
- git keeps its old base URL when it follows a redirect on the retry after a 401, so the node follows a renamed repository's redirect itself.
- The rest, with their dates, are in [Cache parity](../records/cache-parity.md).

## Alternatives rejected

- **Trust the launch assignment's or the runtime token's claim of a branch.** The assignment that scaled a pool up is not the job the runner gets, and `ACTIONS_RUNTIME_TOKEN` is held by the guest.
- **Trust `jobWorkflowRef`.** A push to `feature` can call `owner/repo/.github/workflows/x.yml@main`, which reads as a default-branch job running feature code. The branch comes from GitHub's record of the run.
- **A Git proxy by remapping `github.com` in the guest.** It would terminate TLS for every github.com request, pushes and downloads included, and needs SSH forwarded besides. `insteadOf` rewrites HTTPS fetches alone.
- **Whole-volume last-write-wins for content-addressed caches.** It loses one of two concurrent jobs' writes; the merge keeps both.
- **Refuse every non-default cache block on an older node.** Once every cache is on by default, that pins every Firecracker tier to upgraded nodes through a whole rollout, for defaults an older node only does less with. Only `default-branch` tiers are pinned, because there the older node's reads are wider.

## Amendment, 2026-11-30: reads before the job is bound

**A job's first cache call no longer waits for JobStarted to read (#948).** On the reference deployment that call waited a median of 17 s for the control plane to learn which job the runner took. JobStarted reached it 24 to 47 s after GitHub started the job (#559), while GitHub's REST record of the run named the runner a median of 2 s and at most 4 s after the start (measured 2026-11-29 on run 46249493048, 46 jobs).

- **The token is a pointer, not a proof.** The node reads the `run_id` claim from the payload of the job's own Actions token, the cache service's bearer, without verifying it. It never keeps, logs or sends the token, and passes the number to the control plane as `run` on its cache-authority question (wire 55). This stays inside what this decision rejected: the token's claims grant nothing, as before.
- **GitHub's record of that run is the proof.** For a lease not yet bound, the control plane reads the run's jobs in the tier's repository (`server.EarlyCacheAuthority`). It answers only if a job there is in progress on the runner billet minted for the lease, whose name nothing in the guest chooses. It then reads the run itself, and the fork and event rules above apply as written to its repository, head repository, event, head branch and pull request. A guest that names another run finds no job of its runner, and its lease is answered unbound, as before.
- **Reads only, and provisional.** The early answer (`CacheAuthority.Provisional`) carries the run's ref, a pull request's base and the default branch for reading, and never `WriteOwnRef` or `PublishDefault`. The workflow ref that tells a reusable workflow from the run's own is JobStarted's, and is not known yet.
- **A branch event is answered early only on the default branch.** A tag's push records the tag's name as the run's head branch, which the run record cannot tell from a branch of that name; JobStarted's workflow ref does. Every job may read the default branch, so a tag of its name is given nothing it would not have. A push to any other branch waits for the binding, as before. A pull request's merge ref and an event that reads the default branch are answered early. A node keeps the answer for reads. A save that holds only that answer waits, once a session, for the bound answer that can grant it a write, as the first restore used to; past that wait it goes to GitHub. Publication is unchanged: it is decided at the completion from the binding.
- **Bounded reads.** A lease answers for the first run its node names and no other. That run is read at most once every 3 s and at most 8 times while the node keeps asking, through the installation's App client, and a run that does not name the runner costs one read of its jobs. At most 4,096 leases are remembered at once; a lease past that waits for its binding.

**What it costs.** A job of a reusable workflow pinned to another commit now reads its run's ref for as long as its session keeps the early answer, where the bound answer alone gives it nothing to read (#318). Reads are the pool's under this decision, and the ref is GitHub's record of the run, not anything the job chose. An older node never names a run, and an older plane would ignore one, so the change needs no upgrade order; both wait for JobStarted as before.
