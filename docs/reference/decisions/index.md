# Architecture decisions

Each record states the context, the decision, what was measured rather than reasoned about, and the alternatives that were rejected with the reason. They are cited by path from the code, so they stay where they are.

```{toctree}
:maxdepth: 1

adr-001-control-plane-hosting
adr-002-cloud-compute-backend
adr-003-ceph-rbd
adr-004-terraform-provider
adr-005-runner-image-parity
adr-006-rollouts
adr-007-codebuild-provider
adr-008-state-backends
adr-009-controller-election
adr-010-automatic-updates
adr-011-targets-and-repository-scope
adr-012-steady-advertisement
adr-013-branch-protected-caches
adr-014-guest-image-from-githubs-template
adr-015-typed-composition-root
adr-016-prometheus-metrics
adr-017-workspaces
adr-018-git-proxy-answers-as-github
adr-019-guest-image-corresponding-source
adr-020-npm-registry-interception
adr-021-tart-images-verified-not-published
adr-022-every-linux-image-from-githubs-template
adr-023-fleet-envelope
adr-024-caches-off-firecracker
adr-025-installation-tokens-from-a-broker
adr-026-windows-on-ec2
adr-027-scheduling-from-measured-history
adr-028-host-enforced-egress
adr-029-rerunning-disrupted-jobs
adr-030-rented-bare-metal-pool
adr-031-job-logs
adr-032-job-attach
adr-033-root-disks-on-a-local-thin-pool
adr-034-untrusted-docker-on-private-pools
adr-035-control-plane-api
adr-036-sign-in
adr-037-docker-tier-runs-the-guest-image
adr-038-ssh-attach
adr-039-sealing
adr-040-relay-channel-and-preview-edge
adr-041-workspaces-for-their-owners
adr-042-browser-engine
adr-043-workspace-secrets
adr-044-applications
adr-045-preview-contract
adr-046-browser-contexts
adr-047-browser-sessions
adr-048-keep-an-assignment
adr-049-one-egress-owner
adr-050-embeddable-live-view
adr-051-sharing-a-workspace
adr-052-scheduled-workspaces
adr-053-application-events
adr-054-context-keep-alive
```

| Record | Decides |
|---|---|
| [ADR-001](adr-001-control-plane-hosting.md) | where the control plane runs and what stores its state: one small EC2 instance with SQLite on EBS, recovered by EC2 auto-recovery rather than an Auto Scaling group; why "recovers in minutes" and not high availability |
| [ADR-002](adr-002-cloud-compute-backend.md) | which AWS service runs a job: EC2 instance per job, and why billet signs its own requests instead of taking the SDK |
| [ADR-003](adr-003-ceph-rbd.md) | why every cache is an RBD image in a Ceph cluster on the nodes' own NVMe, how the reference cluster was built, and what a real build costs on it |
| [ADR-004](adr-004-terraform-provider.md) | why there is no billet Terraform provider before billet has a configuration API |
| [ADR-005](adr-005-runner-image-parity.md) | why matching GitHub's hosted image is a rebuild from GitHub's own declaration, and what it costs |
| [ADR-006](adr-006-rollouts.md) | why upgrading a fleet is one durable decision resolved to a manifest digest, and why the host transaction's order is its safety content |
| [ADR-007](adr-007-codebuild-provider.md) | the CodeBuild backend, and why it does not use CodeBuild's own Actions runner integration |
| [ADR-008](adr-008-state-backends.md) | SQLite and PostgreSQL behind one contract, with one query set serving both engines |
| [ADR-009](adr-009-controller-election.md) | the controller election: a session advisory lock plus an epoch fence, and no failure detector |
| [ADR-010](adr-010-automatic-updates.md) | why a deployment updates itself by default, how the controller's own upgrade is carried out by a root timer on Linux and a launch agent on a Mac, what the transaction skips on a PostgreSQL ledger, and the release watermark that stops an unattended update going backwards |
| [ADR-011](adr-011-targets-and-repository-scope.md) | one control plane serving several GitHub targets, organizations and repositories, each organization with its own App and an account's repositories with one (amended 2026-11-30, #978), each repository target's tokens narrowed to it; why a repository target is untrusted-only and holds the wider `administration: write` grant; what the Actions service answered at repository scope |
| [ADR-012](adr-012-steady-advertisement.md) | why every tier advertises what it could run rather than what it holds, why capacity is bought when a runner starts, and what the two shipped designs that reserved before advertising cost |
| [ADR-013](adr-013-branch-protected-caches.md) | how a pooled runner's caches publish: by the ref GitHub proves at the completion, in a namespace of the pool's static repository, with every cache on by default where a tier can have it |
| [ADR-014](adr-014-guest-image-from-githubs-template.md) | why the Firecracker guest image is GitHub's own runner-images build, run under systemd-nspawn on Ubuntu's cloud root filesystem, with every difference in one reviewed file |
| [ADR-015](adr-015-typed-composition-root.md) | why billet assembles itself in one typed composition root rather than a dependency-injection container, how the control plane's startup order became proof types, and the lint that keeps the roles built in one place |
| [ADR-016](adr-016-prometheus-metrics.md) | why billet serves Prometheus metrics through one package and only when asked, what the client costs in the binary, and why the profiler is loopback only |
| [ADR-017](adr-017-workspaces.md) | proposed: workspaces, long-lived environments forked from a warm Firecracker snapshot; why only an explicit request stops one, why nothing in a warmed stack runs until a fork is made unique, why a suspension is private and proved durable before its VM stops, why previews need no listener on a node and each workspace gets an origin of its own, and why repository access is a separate GitHub App that entitles no one by itself |
| [ADR-018](adr-018-git-proxy-answers-as-github.md) | why the Git proxy serves a job GitHub authorised any object its repository's mirror holds, as GitHub does; why anything the mirror cannot do goes to GitHub, a refresh belongs to no request, and the proxy reaches GitHub over HTTP/1.1 with every request body whole |
| [ADR-019](adr-019-guest-image-corresponding-source.md) | why every guest release carries the corresponding source of what it redistributes under a GNU license as its own assets, rather than a pointer to Launchpad or a written offer, where each source version is kept, and what that costs a release |
| [ADR-020](adr-020-npm-registry-interception.md) | why the node may serve the public npm registry to its guests through the Actions cache's interception, a second intercepted host; why only an anonymous read is ever cached, why one store per node serves every trust class, how a stalled fetch is retried and a stale document served, and why it starts off by default |
| [ADR-021](adr-021-tart-images-verified-not-published.md) | why billet publishes no macOS or Tart Linux image and what Apple's macOS and Xcode licences say about redistributing one; how a Tart tier's `@verified` boots a copy of a local base VM billet probed, why a macOS slot is a lock the guest's own process holds and a probe yields to a job, and why a runner's deadline is kept apart from whether the image boots |
| [ADR-022](adr-022-every-linux-image-from-githubs-template.md) | why the arm64 guest and the EC2 AMI on both architectures run GitHub's own template too, with one scoped difference list; how the AMI builder proves it finished; why an AMI installs a left-out component only when `images.accept` names it; how one release carries both architectures without a new manifest or channel schema, and carries the last good arm64 image forward when its build fails; why generations and tiers carry an architecture |
| [ADR-023](adr-023-fleet-envelope.md) | the fleet one control plane must schedule, 256 hosts and 4,096 open leases, and what each of its writes may take of the ledger's one writer slot; why a listener renews its leases in one commit a pass, why placement is counted a preference rank at a time, and why the commit's speed is the operator's |
| [ADR-024](adr-024-caches-off-firecracker.md) | which backends the node's caches serve and which are refused for good; why an EC2 node keeps an Actions archive and a build cache as whole objects in S3 rather than a store volume, reached through a relay in the guest; and why the AMI's guest half is cut from the firecracker agent's own text |
| [ADR-025](adr-025-installation-tokens-from-a-broker.md) | why a deployment may hold no App key: a broker over mutual TLS mints only what its registration names, knowing a caller by its key's fingerprint, and how a token reaches a vendored client that only takes a fixed one |
| [ADR-026](adr-026-windows-on-ec2.md) | why the first Windows backend is EC2, with what a KVM guest on a Linux node and a billet node on Windows measured; what a Windows AMI carries against GitHub's `windows-2025` image, built by GitHub's own steps; how the build reports through COM1 |
| [ADR-027](adr-027-scheduling-from-measured-history.md) | why scheduling learns each job's runtime from the deployment's own history, under which key and with which fallbacks, why an overdue job is never predicted to end soon, and why a prediction may choose a host but never decides whether capacity is bought, held or released |
| [ADR-028](adr-028-host-enforced-egress.md) | why a job's network is named and restricted on the host, by its interface and a resolver of its own, with GitHub's runner endpoints in every list and IPv6 refused |
| [ADR-029](adr-029-rerunning-disrupted-jobs.md) | why billet re-runs a job it ended only for a tier that sets `retry.disrupted` and only on GitHub's own record of a lost runner, which causes count, why the request is exact or there is none, how a request whose answer was lost is settled by reading the run, and why the runner App then holds `actions: write` |
| [ADR-030](adr-030-rented-bare-metal-pool.md) | how billet rents Firecracker hosts from a dedicated-server provider and from AWS (bare metal, or a nested-virtualisation type a dated probe proved, by its 2026-12-05 amendment) behind one host-source contract; the pool's shape, where its caches live so it can shrink to its floor, why it grows ahead of demand and shrinks only by drain on proof, why a pool host is never spot, how an ordered host joins without a person only where its source vouches for its key, what a returned host keeps, and why a guest's traffic is policed on the host |
| [ADR-031](adr-031-job-logs.md) | why a job's log is kept on its node and indexed on the control plane, in a file a day of its own, and read back through the node wire |
| [ADR-032](adr-032-job-attach.md) | why a terminal reaches a job's VM over a stream the node dials back, and why a hold on a failed job's VM delays a destroy and never authorises one |
| [ADR-033](adr-033-root-disks-on-a-local-thin-pool.md) | why a node may keep its guests' root disks on a dm-thin pool of its own, over the Ceph golden as a read-only origin, why that pool needs a drive of its own rather than the system mirror or an OSD, and why a capturing tier keeps RBD clones |
| [ADR-034](adr-034-untrusted-docker-on-private-pools.md) | why a Docker node may run untrusted work when its operator accepts the shared kernel, and only for a pool GitHub proves private before every registration |
| [ADR-035](adr-035-control-plane-api.md) | why the control plane's HTTP API sits behind an edge of its own, off by default and served by the controller only, what authenticates a request and what a repository reader is shown, and why the Go types are the schema |
| [ADR-036](adr-036-sign-in.md) | why a person signs in with a sign-in GitHub App of the deployment's own rather than the runner App or an OAuth App, why sessions are kept as hashes and the person's GitHub token only in memory, how a revocation ends what a session authorised, how a configured issuer is trusted, how an identity-aware proxy's token signs a person in and holds their session, and how a person an issuer signed in links their GitHub account |
| [ADR-037](adr-037-docker-tier-runs-the-guest-image.md) | why a Docker node makes its runner container from billet's signed guest image itself rather than billet publishing one, why it carries the whole toolset under the name a Firecracker tier uses, why `@verified` resolves by image id and never pulls, and why what a deployment accepts is completed in a container and flattened |
| [ADR-038](adr-038-ssh-attach.md) | why the user who triggered a job reaches its VM over SSH with a key their GitHub account lists, through a gateway on the controller and the stream the node dials back; who may, read from GitHub's record of the run attempt the job ran in and their write access now; and why the gateway is an end of the terminal's frames |
| [ADR-039](adr-039-sealing.md) | how billet seals what it keeps at rest on someone's behalf: one envelope encryption shared by workspace secrets and browser contexts, keys the ledger names and never holds, rotation, crypto-shredding, and the keys' custody across backup, restore, a standby and a retirement |
| [ADR-040](adr-040-relay-channel-and-preview-edge.md) | proposed: why a node dials one relay channel and the plane opens every terminal and preview stream on it, why a refusal is billet's own words, why previews are served on a domain of their own at an origin per workspace and port, how a preview session is handed off from a control-plane session and ends with it, and what the edge strips before anything reaches a guest |
| [ADR-041](adr-041-workspaces-for-their-owners.md) | how a workspace's owner reaches it from their own terminal and their agent's tools: an authorisation server on the edge whose tokens are hashes acting for a GitHub person by id, consent bound to its request, the device grant for billet's command line alone, an MCP endpoint over the official SDK authorised by the edge's grant alone, `billet ws`, and what a remote connector needs exposed |
| [ADR-042](adr-042-browser-engine.md) | why every browser feature runs one engine in the guest, reached over four vsock ports and started only on a fork made unique; why its identity is applied by Chrome's own switches and verified from a page, never emulated, headful on Xvfb so the user agent is Chrome's own; why CDP is Chrome's own port behind the engine's proxy; and why a profile is packed by allowlist under a policy that stores no password or autofill entry |
| [ADR-043](adr-043-workspace-secrets.md) | why workspace secrets are one store whose names and paths are declared in billet by someone proved to write the scope, a narrower scope winning by name; what is refused whoever declares; why each value is sealed through billet's one sealing for its declaration and version, before the ledger's transaction and recorded only if nothing moved; and why delivery goes through the workspace's one delivery stage, never MMDS |
| [ADR-044](adr-044-applications.md) | why a program that calls the API is a principal of its own, registered by an operator and owned by a served account by GitHub's id; why its keys are shown once, kept as hashes, listed by prefix, scoped to a closed set and the API's alone; how a revoked key ends what it is running through the watch that ends a revoked token's; and why its quotas are admitted by one rule in the transaction that writes and refused with 429 naming which |
| [ADR-045](adr-045-preview-contract.md) | why a preview keeps the edge's credentials from its guest by where it is served (no identity front end over the preview domain, no other service's cookies on it, the edge's audience issued to no guest's application) rather than by what is stripped; why the stripping stays as defence in depth, reading an issuer's token as the edge's only by its audience; why the sign-in broker hands a callback only the code flow's answer; and why a front end's breach is counted and said, never refused |
| [ADR-046](adr-046-browser-contexts.md) | why an application's browser state is a context keyed by its own id, whose version is ready only once its sealed object reads back whole; why the control plane seals and stores it and a node holds no key or store credential; why a context has one writer, its open persisting session, refusing another with 409; why its identity is pinned and moves forward only; and why deletion destroys its data key |
| [ADR-047](adr-047-browser-sessions.md) | why an application's browser session is a workspace compute of its own kind rather than a lease, released only on its VMM's proof while every timeout only asks; why a session is ephemeral, a context being the seam; why its start learns the guest's own fields, explicitly; why it is reached only through the edge; and why a live view is a token bound to one session and mode, carried in the WebSocket's subprotocols and kept as a hash |
| [ADR-048](adr-048-keep-an-assignment.md) | why a GitHub.com assignment billet cannot back yet is kept rather than declined, as a ledger row ended only on GitHub's word, since nothing acquires or gives one back; why one no runner will take buys a runner ahead of the admission order after two minutes, bounded by GitHub's five-minute pickup deadline, the allocator and GitHub's count; and why GHES's offers are not kept |
| [ADR-049](adr-049-one-egress-owner.md) | why one node owns a network namespace's egress tables, by an exclusion taken before it reads the kernel, rather than each deployment its own tables; why a process that cannot take it touches nothing and says who owns them; why rules another process left come off a name only when no device holds it; and why billet's real Firecracker tests run in a namespace of their own |
| [ADR-050](adr-050-embeddable-live-view.md) | why an application's end user is shown a session's live view in an anonymous page the edge serves, handed its token by `postMessage` or the React Native wrapper's injected call and never in a URL; why the page's frame-ancestors are its application's embed origins, set by the operator or the application, and `'none'` whenever they cannot be proved; why a phone types through a native field mirroring the remote one; and why each view is held to a bandwidth budget between frames |
| [ADR-051](adr-051-sharing-a-workspace.md) | how an owner shares a workspace with a person or with its repository's writers, as viewer or collaborator; why a share is proved again through GitHub at every use and revoked at once; why a collaborator is told they drive the agent on the owner's sign-in; and why an application's sign-in is brokered for the owner alone |
| [ADR-052](adr-052-scheduled-workspaces.md) | why a schedule is its owner's request made in advance, fired once a slot by the controller and proved again by GitHub's ids before each run's workspace is created; why could-not-tell holds a run until its grace rather than starting it late; why the prompt rides only a launch that begins its conversation, and reaches the agent's command through a root-written file rather than tmux's; why the guest's word ends only its own run, and GitHub's says which pull request it opened |
| [ADR-053](adr-053-application-events.md) | why an application's events are written in the transaction of the change each tells, from a closed set carrying nothing a guest or a site wrote; why each application's stream is numbered by a counter on its row; why its operator, never a key, sets its webhook, kept sealed; and why a delivery is signed as Standard Webhooks describes, sent through the alerts' bounded sender, tried ten times over about three hours and then reported |
| [ADR-054](adr-054-context-keep-alive.md) | why a context is kept signed in by a probe its own engine runs, of a page and two selectors each needing positive evidence; why only a proved sign-in is saved and a sign-out is told once and then waits for a newer version; why an unknown is tried again and never told; and why the cap on keep-alive sessions is the deployment's until a run records its own egress |
