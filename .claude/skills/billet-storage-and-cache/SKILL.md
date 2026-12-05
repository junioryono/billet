---
name: billet-storage-and-cache
description: "Load when touching sites, internal/store (generations, writer leases, fences, pointer CAS), the Ceph RBD store or the EBS+S3 store, any cache the node serves (Docker store, sticky disks, the Actions cache, the Git mirror, the Bazel/Buck2 remote cache, the Go build cache), tiers[].cache.publish, the actions in actions/, the conformance workflow, `node.ceph`, `node.ebs_s3`, `node.cache` or `billet cache *`; or when a cache is stale, a clone fails, a publication is refused, or a job cannot resolve names."
---

# Sites, stores and caches

## What this area is

A site is a place where compute and its storage share a fast network (`sites[]`, `store: ceph | ebs-s3`). A node reports its site at registration, a tier may pin one, and the control plane refuses a node whose provider cannot use the site's store. `internal/store` is the contract every cache implementation satisfies: immutable named generations, copy-on-write clones held under active leases, a writer lease for publication and a fenced pointer advanced by compare-and-swap. `internal/store/ceph` drives RBD through the `rbd` command for firecracker sites; `internal/store/ebss3` uses EBS snapshots and an S3 pointer for EC2 sites. On the node, `internal/node/actions_cache.go`, `actions_proxy.go` and `actions_volume.go` intercept `actions/cache` traffic for Linux firecracker and EC2 tiers, with `actions_objects.go` and `casblobs.go` where the store keeps whole objects (ADR-024). `actions/stickydisk`, `setup-docker-builder`, `stop-docker-builder` and `build-push-action` are the published actions. `docs/reference/decisions/adr-003-ceph-rbd.md` records the cluster and its measurements; `docs/operating/actions-cache.md` is the operator page.

Each invariant below is one line here and stated in full, with the incident or measurement behind it, in the reference file its group names. Read the reference before changing anything the invariant covers.

## Invariants

### Sites, stores and discards: [references/stores.md](references/stores.md)

- **Storage is a property of the site, not of the compute backend.**
- **A cache writer lease is not a capacity lease.**
- **On Ceph, a key's fence record is collected once nothing else names the key, and a counter keeps its fences monotonic (#944).**
- **A writer lease that will not publish is released, and a release is exact.**
- **Ceph is driven through the `rbd` command, and every naming rule is pinned to what rbd does.**
- **Clone v2 is a requirement, and two settings decide it.**
- **A real build on RBD costs 2%, and the fio number that said otherwise measured a machine doing nothing but IO.**
- **The ebs-s3 store's first real publication was refused twice by things every fake accepted.**
- **A candidate is verified as it is published, not only as it was written.**
- **A Firecracker node on AWS metal attaches its site's volumes to its own instance, and detaches one only on proof nothing holds it (ADR-030, #827).**
- **EC2 carries one instance's attachments out in order, so a self-attaching store detaches one at a time, after its waiting attaches (#861).**
- **Every device billet maps fails an OSD request after five minutes, rather than waiting for ever.**
- **A volume whose writes never reached its storage is discarded, never published, and the kernel says so once.**
- **A recorded device number is never acted on until the kernel's table proves it is still the volume's.**
- **A discard is storage, not compute, and never runs on the node's command path (#223).**
- **On Ceph, a discard moves to the trash and the node's sweep deletes (#280, #292).**
- **A superseded generation outlives its last use by an hour, not its key's retention (#799).**
- **A candidate is named in its session's record before it is made, and one its publication gave up goes (#1523).**
- **Past a fill of the pool, the generations unused longest go ahead of their retention.**
- **An eviction to a goal goes in short steps, reading the pool between them (#1524).**
- **A compaction is a clone and a flatten, never `rbd cp`.**
- **Every cache image carries object-map, and every command that changes one keeps the kernel client (#394).**
- **Storage background work yields to jobs (#394).**
- **An intact orphan volume is reclaimed by an operator, on proof, through the trash (#301).**
- **A kernel mapping no job accounts for is unmapped on proof, never forced, and counted (#494).**
- **A golden's system disk is the builder's clone, renamed in place and labelled, its files shared beside it, and only a reclaim its own deployment asks for removes it (#508).**
- **A node's origin clone is one read-only map of one generation, proved that generation's before it is booted from, and the kernel refuses its release while a volume reads it (ADR-033).**
- **A breaker per node and store stops jobs asking a store that has stopped answering, and decides nothing else (#531).**
- **A workspace's checkout is `workspace-<id>` in the cache pool, mapped on one host at a time and never swept (#976).**
- **A credential home's key is handed out only once its caps read back exactly confined, and a home's storage is bounded by its pool's quota, never its own (#513).**

### A store of whole objects, on EC2: [references/objects.md](references/objects.md)

- **On `ebs-s3`, a cache whose unit is a file is objects, not volumes, and that was measured.**
- **The guest half is the firecracker agent's own text, cut out at build time.**
- **A commit's condition decides the race, and asks the object when its answer is lost.**
- **A read leaves no trace on an object, so retention is written down: a marker, or a record.**
- **A relay that started proves nothing about the node, so the entry point asks before anything names it.**
- **A TLS socket can be readable with nothing for the application, and the relay's handshake is part of its dial.**
- **What one job can make a node hold is bounded per node, not per archive.**
- **An upload holds its session, so sessions upload side by side, and a commit does not hold its session at all.**

### The Actions cache, the kill switch and publication: [references/actions-cache-and-publication.md](references/actions-cache-and-publication.md)

- **The Actions cache is a DNS remap of one origin, serving three methods.**
- **The npm cache is a second remapped origin, on by default for every firecracker Linux tier since 2026-10-25, answering only anonymous reads from the node's own store (ADR-020).**
- **A tunnel the node answered is ended by the client's close, never the node's, and only a whole answer framed by its length may wait for it (`closeAfterClient`, #697).**
- **A store and a listener are halves of one thing, and `billet check` is where the mirror is caught.**
- **The kill switch is central, per cache, and consulted before every local operation.**
- **What the cache did for a job is recorded as an observation, from a closed vocabulary, first observation kept.**
- **A CONNECT never waits on a session's lock, and a block in transfer holds only its archive, shared (#694).**
- **The conformance workflow is consumer-owned and pinned.**
- **Caches are a deliberate cross-job channel, and `tiers[].cache.publish` gates publication (#226, ADR-013).**
- **Guest volumes never become host file authority.**
- **Every cache is on by default where the tier can have it, and a default that cannot run is off, never refused.**
- **Default-branch publication is deferred, journaled and off the command path.**
- **A trusted-only tier's Docker store is published in line, so the guest waits for its settlement as long as the node may take.**

### Sticky disks, the Go and Bazel caches and the Git proxy: [references/build-caches.md](references/build-caches.md)

- **Sticky disks and the builder actions.**
- **Go and Bazel share a content-addressed host volume per session (`casvolume.go`).** A damaged generation starts over, on a check's proof.
- **The Go helper and the Bazel credential helper are billet itself, in the guest.**
- **The Git proxy serves github.com fetches from a mirror, and only what GitHub would give that job (`gitproxy.go`).**
- **A mirror is refreshed by only what moved and repacked after a refresh, never on a request; pruning has the mirror alone, and removes an unreachable object no sooner than fourteen days after the first pass that set it aside (`gitmaintain.go`).**
- **A guest reaches its build caches through a relay that waits out a node restart (#374).**
- **What each build cache did is observed like the image store.**
- **The sticky-disk action adds the guest's system bundle to what Node trusts by default, and on a contract 4 AMI it works on an EC2 guest.**
- **A trusted-only sticky disk is published by its own commit, which says in the job's log what became of the write, and a cas loss by name.**

Measured facts for this area, dated: [references/measured-facts.md](references/measured-facts.md).

## Checklists

**A new cache or a change to what one publishes.** Publication is gated by `tiers[].cache.publish` and the ref GitHub proves (ADR-013), and `billet-security` holds the bearer and interception rules; read both references before changing either. What the cache did is an observation from a closed vocabulary, first observation kept.

**A change to how a store talks to Ceph or S3.** Every rbd naming rule is pinned to what rbd does, and the ebs-s3 store's first real publication was refused twice by things every fake accepted, so prove it against the real service, not only the fake.

## Where the tests are

- `internal/store/ceph/*_test.go` and `internal/store/ebss3/*_test.go` (including each `writer_test.go`, the conformance shared by both backends), `internal/integration/firecracker_ceph_test.go` (real Ceph growth becomes guest capacity).
- `internal/node/gitproxy_test.go` and `gitproxy_fallback_test.go` (real git against `git-http-backend` configured to answer as GitHub does, every fallback to GitHub, the refresh wait, the idle limit, HTTP/1.1 upstream); `gitproxy_live_test.go` (the same against github.com, and the load run, opt-in); `internal/node/actions_*_test.go`; `internal/ops/cache/*_test.go` (`billet cache`, the conformance gate, the probe's verdict); `internal/ops/host/cephcheck_test.go`, `sitecheck_test.go`, `cachecheck_test.go`.
- `actions/actions_test.go`, `siblingrefs_test.go`, `scripts/cache_conformance_cached_test.go`; the live matrix in `.github/workflows/cache-conformance.yml`.

## Related skills

`billet-config` (sites and store pairing), `billet-providers-local` and `billet-providers-aws` (which backend uses which store), `billet-security` (cache trust), `billet-guest-images` (the golden-image generations that share the Ceph client).
