# ADR-037: A Docker tier runs billet's guest image as a container

Accepted, 2026-11-30. Issue #979.

## Context

The Docker tutorial's tier image is `ghcr.io/actions/actions-runner:latest`: GitHub's runner on Ubuntu 24.04 and little else. Walking the tutorial on 2026-11-30 (#966) measured what that costs: `actions/setup-node` downloaded Node on every job, because the image has no tool cache, and a workflow written for a hosted `ubuntu-24.04` that uses what that image has preinstalled (language runtimes, CLIs, the tool cache) fails or spends its first minutes installing it. Changing only `runs-on` works for a workflow that sets up its own tools and not for the rest, which is most of what the tutorial promises.

billet already has the hosted toolset as an artifact. The Firecracker guest image is GitHub's own `ubuntu-24.04` template, run on Ubuntu's base ([ADR-014](adr-014-guest-image-from-githubs-template.md), [ADR-022](adr-022-every-linux-image-from-githubs-template.md)), built weekly, gated, signed with Sigstore by `guest-image.yml` on `main`, and published with the corresponding source of what it redistributes under a GNU license ([ADR-019](adr-019-guest-image-corresponding-source.md)). It is about 41 GiB used on x86_64 (2026-11-04) and packs to about 15 GiB of release parts. It leaves out the five components whose licenses forbid billet redistributing them (#584): the Android SDK, the CodeQL bundle, Firefox, Google Chrome and Microsoft Edge.

Four things had to be decided: how much of the toolset a container carries, where it comes from and how it is verified, what a tier and `billet init` name, and what the container still cannot do.

## Decision

**A Docker node makes its container from the published guest image itself.** `billet images pull` on a Docker node fetches the same signed manifest and root filesystem a Firecracker node does, through the same `imagesource` policy, channel, mirrors and `--from` sideload, and verifies each the same way. It then:

1. mounts the image read-only (`-o loop,ro,noload`, so even the journal is not replayed);
2. reads `/etc/billet-image-env` through an `os.Root` of the mount, so no link leads out of the image;
3. archives the tree with tar (numeric owners, file capabilities kept) into `docker import`. The image is given that environment as its `ENV`, `USER runner`, `WORKDIR /home/runner/runner` and `CMD ["./run.sh"]`, so a tier's default runner command runs the runner. It is made without `/var/lib/docker` and `/var/lib/containerd`, whose pre-pulled images no daemonless container can use, and without `/boot`.

Both exit statuses of the pipe are verdicts: an archive cut short is a valid tar to docker, which imports what it got, so an import beside a failed tar is removed. The image is read back with `docker image inspect` and held to every variable, label, the user, the directory and the command it was asked for.

**What is published does not change.** No new artifact, no new signature, no change to the build workflow or to the seam frozen between `guest-image-build.yml` on `main` and the release tree it builds (`TestTheGuestImageWorkflowsSeamWithTheReleaseTreeIsFrozen`). The corresponding source the release already carries covers the container, which holds nothing the release does not. Publishing a container centrally was the alternative. It would have needed a second signed manifest, more of the hosted publish job's disk beside a 20 GB set per machine (or `packages: write` on a build leg that runs a branch's scripts), a change to the frozen seam, and a release cut before the weekly build could make one. The cost of deriving on the node is the node's: Linux and root for the mount, the download, and the disk the conversion holds at once.

**The whole toolset, under the same name.** A Docker tier names `ubuntu-2404-x64@verified` (or `ubuntu-2404-arm64@verified`), the spelling a Firecracker tier uses: on both backends it is billet's published image of that name, the newest this node proved. A curated subset (runtimes and the tool cache, without .NET, Haskell, Swift, Julia or PowerShell's modules) would have been a second list to keep true beside GitHub's toolset, and `-ubuntu-2404` in a label would then claim less than a hosted runner has. Any other image a Docker tier names is still a registry reference docker reads as it is.

**`@verified` resolves to a record the pull writes, by image id, and is never pulled.**
- The record is `<node.state_dir>/container-images.json` (`internal/containerimage`, a leaf), written whole and only after the image is proved, under a lock beside it. Beside it, `container-images.mount` names the mount a pull holds while it reads the guest image, written before the mount is taken and removed once it is proved down, so the next pull or reap takes down what a killed pull left, once the kernel shows it is that mount: reached without following a link, read-only ext4 on a loop device whose file is in the same staging directory, and detached through the descriptor that was judged. A pull goes no further while such a mount stands.
- Each image is tagged `billet.invalid/<deployment>/<name>:<generation>`. The registry never resolves (RFC 6761), so nothing can be pulled under the name, and the tag keeps `docker image prune` from removing the image as dangling.
- Images carry `sh.billet.image.*` labels and never the `sh.billet.owner` label the provider lists its jobs by, because a container inherits its image's labels.
- A launch resolves the name through the record, at each launch, and runs the image by id with `--pull never`. No record refuses the launch, naming `sudo billet images pull`; a record that cannot be read refuses too, never read as "none". An image an unpromote or a reap removed between the resolution and the run (docker answers "No such image") is resolved once more, and run when the record now names another.
- `@verified` is not a docker digest (`<algorithm>:<hex>`), so the two spellings cannot be confused.

**The image is proved before it is recorded.** A container of it runs once with no network, as the image's own user, with `--pull never`, for at most two minutes. Its runner must answer as the version the manifest names, the runner account's `sudo -n` must work (hosted workflows use it), and `ImageOS` must be in its environment. The probe container must be proved gone.

What the deployment accepts is asked again immediately before the record is written, and a change refuses the image: it would lack a component accepted while it was made, or carry one withdrawn.

A pull that fails anywhere removes every image it made and records nothing, with two exceptions:
- an image owed is counted before docker is asked for it, because a CLI that failed may have left one;
- a record write that failed after its rename names the image, so the image is kept unless the record is read and proved not to.

A pull and a reap each start by removing what an earlier pull, killed between its import and its record, left:
- first its probe and completion containers, by their labels, which pin their images;
- then every image labelled this deployment's that the record does not name.

The sweep removes an unrecorded image only on evidence it was superseded: its own labels name an image and a generation billet writes, and the record holds a newer generation of that name. Anything else is kept and reported. That covers a state directory restored from before the last pull, or from before the first, and labels it cannot judge. What a pull owes on its way out runs on a bounded context of its own, so a daemon that never answers cannot hold the mount and the lock.

The mount is taken down whatever the mount answered. A mount that will not come down fails the pull and keeps its staging, which the raw image is under.

**What a deployment accepts is completed in a container, never on the host.** A Docker node completes an image with each component its `images.accept` names, or its control plane's (read from the record a registration writes, as on Firecracker). The completer the image carries (`/opt/billet/complete/run`, completion contract 1) runs in a container of the imported base image: root inside it, default capabilities, a bounded time, and a report directory of its own bound in. Only its report decides, judged by the same lines a microVM's is (`checkCompleterLines`), and nothing it wrote is quoted. Then the container is flattened with `docker export | docker import` into the recorded image, with the environment the completer wrote again, and the container and the base are removed.
- *Not a chroot on the host,* which the build's own trial uses: root in a chroot can mount, load modules and reach devices, while an unprivileged container is the boundary every job on a Docker node already runs in.
- *Flattened, not committed:* overlay2 has no metacopy, so the completer's closing `chmod -R` of `/opt` and `/usr/share` copies each file up, and a committed layer would carry a second copy of each (the build's trial measured 24 GiB for Firefox without metacopy). A flattened image is the size of what it holds.

**`billet init` keeps `ghcr.io/actions/actions-runner:latest` as its default.** What `init` writes runs as it is, and the toolset image needs a root pull, after the node has registered, before a tier has anything to run: about 15 GiB downloaded, about 150 GB free while it is made and 53 minutes on the host it was measured on. The tutorial says when to choose it, and `billet init --image ubuntu-2404-<machine>@verified` writes it. `init` labels its tiers `-ubuntu-2404` as it does for the runner image, and refuses another machine's image by its flag.

**An older node is never sent the spelling.** A Docker node before wire 53 (`nodeapi.VersionDockerVerified`) hands `<name>@verified` to `docker run`, which refuses it as a reference, so every launch would fail:
- placement passes over such a host for a tier naming it (`alloc.DockerVerifiedWireVersion`);
- the plane refuses it at dispatch and again at delivery;
- `billet check` on the control plane names the older hosts.

It is reported, not refused, because nothing on an older Docker host reads the file's image as a name.

**The refresh takes up each week's image.** `billet images refresh` on a Docker node whose tiers name `@verified` pulls when the channel's image was built after the newest the node made, or when what the deployment accepts changed since. It then reaps to two images of each name (`--keep`), because each is the whole toolset. `billet local up` arms `billet-images-refresh.timer` on such a node. `billet images list`, `reap --keep N` (never the newest; never an image docker refuses to remove because a container uses it) and `unpromote <name>@<generation>` (never the only one) work on the record. An unpromote marks the entry withdrawn first, so `@verified` resolves past a bad image a job still runs on at once; the entry stays, withdrawn, until docker has removed the image, which a reap asks again for each time. Refresh and `billet check` ask docker whether the newest recorded image is still there: one a prune removed is pulled again and reported, and one docker cannot answer about is could-not-tell, never current. A host upgrade's image step stays Firecracker's alone: a container runs no guest agent, so no guest contract a release moves makes its image unusable.

## What it cannot do

- **`docker build` in a job.** The container has Docker's CLI and no daemon, and billet hands it no socket (measured in #966). A [Firecracker host](../../deploying/linux-firecracker-host.md) runs a daemon in each guest.
- **macOS or any host without loop mounts.** The conversion mounts an ext4 image, which needs Linux and root. A Docker node on a Mac keeps a registry image, and the pull refuses there, saying so.
- **podman is not measured.** `--pull never`, `import --change`, `export` and `cp` exist there too; nothing here was run against it.
- **The kernel is the host's,** as for every container (ADR-034): what the guest image's own kernel provides is not there.

## Measured

What the first pull, the completion and a workflow on the tier measured on billet's shared Linux host is recorded in [A Docker tier on billet's guest image](../records/docker-toolset-image.md).
