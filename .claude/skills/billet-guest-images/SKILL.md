---
name: billet-guest-images
description: "Load when touching the vendored runner-images template or its nspawn build (scripts/runner-images, run-runner-images.sh, runner-images-nspawn.sh), internal/runnerimages, the guest image and kernel builds in scripts/, the kernel config gate, internal/imagesource, internal/provenance, `billet images`, internal/runnerrelease or `billet runner check`, the EC2 AMI, the guest-image or runner-release workflows, or a tier's `image:`; or when an image fails to verify, pull, boot or be reaped."
---

# Guest images, kernels and the runner deadline

## What this area is

A Firecracker job boots a golden image: an Ubuntu 24.04 rootfs with Docker, the Actions runner and a small agent that reads its registration from the metadata service. It lives in Ceph as an RBD image with immutable snapshots called generations, and every job gets a copy-on-write clone. billet builds it once, centrally (`.github/workflows/guest-image.yml`, weekly), signs the manifest with Sigstore, publishes a dated `guest-YYYYMMDD-HHMMSS` prerelease and advances a signed pointer on the `guest-channel` branch; a deployment pulls it with `billet images pull`. The EC2 backend boots an AMI `billet ami build` makes by running the same template on an EC2 builder (ADR-022). `scripts/runner-images` vendors GitHub's `actions/runner-images` tree at one commit and the guest build runs it; `internal/runnerimages` vendors GitHub's `toolset-2404.json` and `toolset-2404-arm64.json`; `internal/imagesource` fetches and verifies; `internal/runnerrelease` knows which `actions/runner` is installed and how close to refusal it is. `docs/reference/decisions/adr-005-runner-image-parity.md` records what parity costs.

Each invariant below is one line here and stated in full, with the incident or measurement behind it, in the reference file its group names. Read the reference before changing anything the invariant covers.

## Invariants

### Building the image: [references/image-build.md](references/image-build.md)

- **The guest image is GitHub's own build, run on Ubuntu's own base (#250).**
- **The template drifts from what it downloads, and each drift is carried as a difference until the pin moves.**
- **A script billet must change is a hashed copy run in its step's place (`replace:`), never an edit of `upstream/`.**
- **The nspawn driver proves what it stops, three ways, before the workspace is touched.**
- **The published image leaves out what billet may not redistribute, and carries what completes it (#584).**
- **The coding agents a workspace runs are components billet's own completer installs, from their vendors' releases at a pinned version and sha256, and every image offers them (#1151).**
- **The build runs on a fleet tier, not a hosted runner.**
- **The build legs check out the release the stable channel names, never `main`.**
- **The agent trusts a registry mirror's authority for that mirror alone (#543).**
- **The guest carries billet itself, for the build caches (#226).**
- **The browser engine's unit is in every image, wanted by nothing, and its Chrome is the licensed component (#1021, ADR-042).**
- **The template's GitHub API lookups carry the build's token, to api.github.com alone, from a tmpfs that never reaches the image (#993).**
- **A step the PowerShell Gallery can fail is retried, and only from where it started (#993).**

### The kernel and the gates: [references/kernel-and-gates.md](references/kernel-and-gates.md)

- **The kernel and the filesystem are a matched pair.**
- **One machine's guest is chosen in one table, in the build and again in the gate that holds it (ADR-022).**
- **A kernel is its machine's file, chosen from its own config (ADR-022).**
- **A guest's kernel carries TUN, and devtmpfs makes `/dev/net/tun` at boot (#1381).**
- **The kernel gate's verdict is its exit status, and billet's own rule is the artifact-level claim.**
- **The gate refuses an image that carries any of the five, and one without its completer or a manifest that declares what its template offers (#584).**
- **The gate refuses an image that ships a tool without the license text the tool's license asks for (#584).**
- **The source manifest is written while apt still has its lists, and the gate holds it to exactly what dpkg installed (#584).**
- **Every guest release carries the corresponding source of what it redistributes under a GNU license, fetched at each exact version from where that version is kept (ADR-019).**
- **The source fetch ends by a deadline, and names what it was still fetching (#993).**
- **Two halves of a gate before an image is published.**

### Publication, verification and pulling: [references/publication-and-pull.md](references/publication-and-pull.md)

- **The manifest is the only thing that needs signing, and it is verified before it is parsed.**
- **Manifest schema 2 splits the rootfs into ordered parts, and the reader shipped before the writer.**
- **A reader reads the manifest named for its machine, and the channel's list of architectures is final (ADR-022).**
- **One workflow run builds both machines, and x86_64 gates the release (ADR-022).**
- **A failed arm64 build carries its last good image forward, and only on proof (ADR-022).**
- **The channel lists what the release carries, read from what the release carries.**
- **A verification acts as the probe's holder only while its lock's name still leads to the file it locked.**
- **A tier says `@verified` or an exact generation, never a bare name.**
- **A generation records its machine, an image holds one, and nothing resolves to another's (ADR-022).**
- **A node takes up a newer published image by itself, and the same image is never imported twice.**
- **An image that leaves components out is completed in a microVM before it is imported, or not imported at all (#584).**
- **`billet check` describes each tier's generation against `images.accept`, and an image that needs a newer billet says so (#584).**
- **A license accepted in the control plane's `images.accept` reaches every node at registration, and either list accepts (#584).**
- **A per-node rebuild timer is gone on purpose.**
- **A Docker tier runs the published image as a container its node makes and proves, never one billet publishes (ADR-037).**
- **The AMI is the same build on the other backend (ADR-022).**
- **A Windows AMI runs the steps of GitHub's windows-2025 template that `differences-windows.tsv` leaves in, and answers to its own contract (ADR-026).**
- **What keeps an image's old generations is each guest contract's rollbacks, and giving them up is an operator's choice (#1525).**

### The runner-release deadline: [references/runner-deadline.md](references/runner-deadline.md)

- **The runner deadline starts at the first release newer than yours.**

Measured facts for this area, dated: [references/measured-facts.md](references/measured-facts.md).

## Checklists

**A change to the image build.** Every difference from GitHub's template is carried as a difference until the pin moves ([references/image-build.md](references/image-build.md)), and both halves of the gate must pass before anything is published ([references/kernel-and-gates.md](references/kernel-and-gates.md)). `billet-shell-gates` holds the rules for the scripts themselves.

## Where the tests are

- `internal/runnerimages/*_test.go`, `internal/imagesource/*_test.go` (policy, multipart, trust root), `internal/runnerrelease/*_test.go` (the window rules), `internal/provenance/*_test.go`.
- `internal/ops/images/images*_test.go`, `imageprobe_test.go`, `imagescompatible_test.go`, `imagesreap_test.go`, `runnercheck_test.go`, `verifypair_test.go`, `tartimages_test.go`, `ami_test.go`; `cmd/billet/nodename_images_test.go` (the node name a certificate gives, through `billet ca issue`).
- `scripts/kernel_gate_test.go`, `scripts/image_manifest_test.go`, `scripts/movingmajor_test.go`, `scripts/guest_image_*_test.go`.

## Related skills

`billet-shell-gates` (the build scripts), `billet-backup-restore` (the durable kernel install and lock), `billet-storage-and-cache` (the Ceph generations), `billet-providers-local` (the kernel pair at launch), `billet-providers-aws` (the AMI), `billet-releases-and-upgrades` (channels and signing).
