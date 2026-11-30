# A Docker tier on billet's guest image

What a Docker node making its runner container from billet's published guest image measured, on billet's shared Linux test host on 2026-11-30 ([ADR-037](../decisions/adr-037-docker-tier-runs-the-guest-image.md), #979). The host: Ubuntu 24.04 on EC2, kernel 7.0 (AWS), 16 vCPU, 32 GiB, one EBS root volume with about 219 GB free, Docker 29.9.2 with its default containerd image store (`overlayfs`). The image: billet's `guest-20261116-075815` release, x86_64, runner 2.338.2, guest contract 10, which leaves out all five licensed components. The channel had expired on 2026-11-26 because no weekly build had advanced it since, so the pull named that dated release with `--source`; an official dated release is held to the same signature policy as the channel's.

## The pull

`sudo billet images pull` in a private mount namespace (`unshare -m`), with `images.accept` empty:

| Phase | Measured |
|---|---|
| Download | eight parts, 14.7 GiB in all, about a minute each from GitHub's release CDN |
| Assemble and decompress | the 80 GiB sparse ext4 file (`zstd -d`), about five minutes |
| Import | `tar` of the read-only mount into `docker import`, about 37 minutes; `docker images` then reports 52 GB, and `/var/lib/containerd` grew by 69 GB |
| Probe, record | seconds |
| Whole pull | 3,157 s |
| Free space | 219,311 MiB at the start, 73,029 MiB at the lowest, 169,731 MiB at the end |

The import is the host's disk. `dockerd` spends a core while it imports. The same 6 GiB tree (half random, half zeros) took 92 s through `docker import` (61 s of `dockerd` CPU) and 102 s through `docker load` of an uncompressed docker-archive (14 s), so loading an archive would not have been faster here.

## A completion

The same pull with `images.accept: [firefox]`, the smallest of the five:

| Phase | Measured |
|---|---|
| Base import | as above, tagged `…-base` and labelled `sh.billet.image.base` |
| Completion | the image's `/opt/billet/complete/run firefox` in an unprivileged container of the base, as root in it, with the image's tests; it reported `installed=firefox 161.0` and exited 0 |
| Flatten | `docker export` of the completed container into `docker import`, about 38 minutes |
| Whole pull | 6,781 s |
| Free space | 219,116 MiB at the start, 72,549 MiB at the lowest |

The flattened image is 53.1 GB in `docker images`, against 52 GB without Firefox, so the completer's `chmod -R` of `/opt` and `/usr/share` is not kept twice. In it, `firefox --version` answers `Mozilla Firefox 161.0`, `geckodriver` is on the path and `GECKOWEBDRIVER` is set, from the environment the completer wrote again. `billet images list` then named the new image `@verified` with `firefox 161.0`, and `billet images reap --keep 1` removed the older record, whose image docker no longer had. `hosted-toolset` passed on the completed image as well.

## The image

A container of the recorded image, run as it runs a job:

- It runs as `runner` (uid 1001, in the `docker` group) in `/home/runner/runner`, and `sudo -n true` succeeds.
- `getcap /usr/bin/ping` answers `cap_net_raw=ep`: tar's `--xattrs` and `docker import` keep file capabilities.
- `RUNNER_TOOL_CACHE` is `/opt/hostedtoolcache`, which holds Node 22.23.5 and 24.22.3, Go, Python, PyPy, Ruby, the Temurin JDKs and the workflow firewall.
- `docker version` reaches no daemon: a job cannot `docker build`.

Docker's own grammar for `--change`, measured with values holding quotes, backslashes, `$`, `${}`, `$()`, backticks, a tab, spaces, `=`, non-ASCII and nothing: each value written double-quoted with `"`, `\` and `$` backslash-escaped reads back from `docker image inspect` byte for byte, for `ENV` and `LABEL` alike.

`docker run ubuntu-2404-x64@verified`, which is what a node from before wire 53 would run for such a tier, fails with exit 125 and `docker: invalid reference format`, and pulls nothing. A launch by id with `--pull never` of an image docker no longer has fails with exit 125 and `docker: Error response from daemon: No such image: sha256:…`, and pulls nothing. `docker image inspect` and `docker image rm` of one exit 1 with `Error response from daemon: No such image: <ref>`, the reference echoed exactly as it was asked by id or by tag, and `docker rm --force` of a container that is not there exits 0 and says nothing. billet reads absence only from a whole line ending in those words for the reference it asked, which is how `billet images refresh` and `billet check` tell an image the record names and docker lost (they said so after the image was removed by hand).

## A workflow written for ubuntu-24.04

`hosted-toolset` in the test organization's `jobs` repository uses what the hosted image has preinstalled with no `setup-*` step: Node, npm, Python and pip, Java 17 and 21 and Maven, Go, .NET, Ruby, Rust, gcc, CMake, the GitHub CLI, the AWS CLI, kubectl, PowerShell, jq, yq, Git and Git LFS, zstd and `sudo`. It then runs `actions/setup-node` for Node 22 and `actions/checkout`. Dispatched on GitHub's `ubuntu-24.04` and on a billet tier naming `ubuntu-2404-x64@verified`, it passed on both:

| | GitHub's `ubuntu-24.04` | billet's Docker tier |
|---|---|---|
| `ImageVersion` | 20261122.23.1 | 20261116.billet |
| `go version` | go1.26.11 | go1.24.13 |
| `java -version` (default) | 17.0.21.1 | 17.0.21 |
| `setup-node` for 22 | `Found in cache @ /opt/hostedtoolcache/node/22.23.5/x64` | `Found in cache @ /opt/hostedtoolcache/node/22.23.5/x64` |
| The job | about 20 s | 12 s, from the container's start |

The versions differ by the six days between the two images, not by what is installed. Asked for Node 20, which neither image's cache holds any more, `setup-node` downloaded it on both.
