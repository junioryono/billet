# billet

[![CI](https://github.com/billet-dev/billet/actions/workflows/ci.yml/badge.svg)](https://github.com/billet-dev/billet/actions/workflows/ci.yml) [![Coverage](https://codecov.io/gh/junioryono/billet/branch/main/graph/badge.svg)](https://codecov.io/gh/junioryono/billet) [![Go Reference](https://pkg.go.dev/badge/github.com/junioryono/billet.svg)](https://pkg.go.dev/github.com/junioryono/billet) [![Docs](https://img.shields.io/badge/docs-billet.readthedocs.io-2980B9)](https://billet.readthedocs.io/en/latest/) [![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**Fast GitHub Actions runners on machines you own, with the cloud as fallback and caches beside the jobs.**

billet runs your GitHub Actions jobs on your own Linux servers and Macs, each job in a fresh VM, and sends what they cannot take to EC2 in your own AWS account. It is open source, one static binary, and nothing is hosted.

Once billet is running and a tier carries what a job needs, the job moves over by changing its label:

```diff
 jobs:
   build:
-    runs-on: ubuntu-latest
+    runs-on: billet-2vcpu-ubuntu-2404
```

> **Pre-alpha.** Jobs run end to end through every backend against real GitHub and AWS, but do not point release or deploy pipelines at it yet. [What is proven](https://billet.readthedocs.io/en/latest/reference/status.html) lists what has run for real, by backend, with dates.

## Contents

- [Why billet](#why-billet)
- [Measured](#measured)
- [Quick start](#quick-start)
- [Deployment shapes](#deployment-shapes)
- [Backends](#backends)
- [How it works](#how-it-works)
- [Security](#security)
- [Documentation](#documentation)
- [Alternatives](#alternatives)
- [Contributing](#contributing)
- [License](#license)

## Why billet

- **Your machines first, the cloud for the rest.** A tier can list `[firecracker, ec2]`: billet fills your own machines first and starts EC2 instances under the same label for the rest, so a busy day spills into the cloud and your workflows stay the same.
- **A fresh VM for every job.** Firecracker microVMs on Linux, tart VMs on Apple Silicon and one EC2 instance per job, each destroyed when the job ends.
- **macOS on the Macs you already have.** tart runs macOS and arm64 Linux jobs; a real Xcode build has run in one. AWS CodeBuild's Mac fleet can run macOS jobs too, alone or behind your Macs.
- **Caches next to the jobs.** On Firecracker hosts and EC2, Docker layers and images, sticky disks and `actions/cache` are served from storage at the same site. Workflows keep using `actions/cache` unchanged.
- **See what your CI is doing.** `billet jobs stats` and `jobs wait` show where time and queueing go, `billet logs search` searches job logs across runs, `billet jobs rightsize` flags jobs on the wrong machine size, and alerts send failed or slow jobs to Slack or a webhook.
- **One command to move.** `billet migrate workflows` rewrites GitHub-hosted labels to your tiers, keeps your YAML's formatting, lists what it could not rewrite, and can open the pull request.
- **GitHub never connects to you.** Nodes connect out to the control plane and the control plane connects out to GitHub, so there is no webhook endpoint, public IP or tunnel to run.

## Measured

From billet's own dated records; each links its hardware, method and raw numbers.

| What | With billet's cache | Baseline, on the same runners |
|---|---|---|
| Docker rebuild after a one-file source change (`setup-docker-builder`) | 2 to 15 s | 26 to 143 s with no cache, 19 to 56 s from a registry cache |
| Docker rebuild with nothing changed | 1 to 2 s | 27 to 142 s with no cache, 5 s from a registry cache |
| Save 1 GiB with `actions/cache` | 17.91 s | 47.51 s from GitHub's cache |
| Restore it, first and second time | 22.06 s, 4.79 s | 31.87 s, 20.60 s from GitHub's cache |

- **Docker rows:** medians of three series per cell for Go, Rust, Node and Python projects, on 4 vCPU guests of an EC2 m8i.4xlarge node, 2026-11-05 ([record](docs/reference/records/docker-builder.md)).
- **Cache rows:** one pair of runs on billet's EC2 c7i.2xlarge runners in us-west-2 with incompressible data, 2026-11-05; the baseline tier had billet's cache off, so GitHub's cache served it ([record](docs/reference/records/cache-parity.md)).
- **No row is a GitHub-hosted runner.**

## Quick start

One Linux machine with Docker, a GitHub organization you own (or a private repository of yours), and about fifteen minutes.

```bash
curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh | sh

billet init --org your-org --accept-shared-kernel --config ~/billet.yaml   # or --repository you/repo
billet github-app create --org your-org --config ~/billet.yaml             # creates and installs the App, in a browser
billet check --config ~/billet.yaml                                        # proves the credential and the config

billet server --config ~/billet.yaml   # the control plane; and in a second terminal:
billet node --config ~/billet.yaml     # the machine that runs jobs
```

Then change one line in a workflow:

```yaml
jobs:
  build:
    runs-on: billet-2vcpu-ubuntu-2404   # was: ubuntu-latest
```

Pushes and pull requests run on your machine, in a fresh container each. `--accept-shared-kernel` is you agreeing that jobs from your **private** repositories share this machine's kernel; billet checks with GitHub before every job that no public repository can reach these runners. [Get started](https://billet.readthedocs.io/en/latest/getting-started/index.html) walks every step, and what to do when GitHub asks you to confirm access.

## Deployment shapes

| Goal | Control plane | Compute | Guide |
|---|---|---|---|
| Try it on one computer | `billet server` and SQLite on it | Docker on the same machine, for private repositories | [Single host with Docker](https://billet.readthedocs.io/en/latest/deploying/single-host-docker.html) |
| One Linux server, real isolation, a persistent cache | on the server | Firecracker guests and a Ceph pool on its disks, converged by Ansible | [A Linux Firecracker host](https://billet.readthedocs.io/en/latest/deploying/linux-firecracker-host.html) |
| macOS or arm64 Linux jobs on a Mac you own | local, on the Mac, or in AWS | tart VMs on Apple Silicon | [Run jobs on a Mac](https://billet.readthedocs.io/en/latest/deploying/mac-tart.html) |
| Everything in AWS | a small EC2 instance, SQLite on EBS | one EC2 instance per job | [AWS with EC2](https://billet.readthedocs.io/en/latest/deploying/aws-ec2.html) |
| Managed macOS in AWS | in AWS | CodeBuild on a reserved Apple Silicon fleet | [AWS with CodeBuild](https://billet.readthedocs.io/en/latest/deploying/aws-codebuild.html) |
| Owned hardware first, the cloud when it is not there | a small EC2 instance | local Firecracker, then EC2, under one label | [Hybrid](https://billet.readthedocs.io/en/latest/deploying/hybrid-owned-hardware.html) |
| Controller failover | active and passive controllers on PostgreSQL | any fleet | [PostgreSQL and active-passive](https://billet.readthedocs.io/en/latest/deploying/postgres-and-active-passive.html) |

[Choose a shape](https://billet.readthedocs.io/en/latest/deploying/choose-a-shape.html) compares them by failure domain.

## Backends

| Backend | Runs on | Jobs at once | Boundary | Fork pull requests |
|---|---|---|---|---|
| `firecracker` | Linux with KVM and Ceph | as many as the host's vCPU and memory hold | a microVM under the jailer: its own kernel, chroot, uid, cgroup, seccomp | with a separate untrusted bridge |
| `tart` | Apple Silicon | as many as the Mac's vCPU and memory hold; macOS guests also share the Mac's `macos_vm_limit` (default 2, Apple's licence) | a VM under Apple's hypervisor; macOS or arm64 Linux guests | with softnet isolation |
| `docker` | anywhere with Docker | as many as the host's vCPU and memory hold | a container sharing the host kernel | refused; private repositories' pull requests only with `untrusted_isolation: shared-kernel` |
| `ec2` | AWS | one instance per job | one instance per job, destroyed with it | with a separate security group |
| `codebuild` | AWS | one build per job, within the fleet's capacity or the account's concurrency quota | one build per job on managed hosts, Linux or Apple Silicon | refused |

On your own machines a job takes its tier's vCPU and memory from the host's budget, and billet starts another wherever that budget still fits one, so one server runs many jobs side by side. Every backend also holds each tier to its `max_concurrent` and the deployment's resource ceiling, and a job that is starting or being torn down still counts.

Storage is a property of the site: a Ceph pool for Firecracker hosts, EBS snapshots with an S3 pointer for EC2. The ledger is SQLite on local disk by default, or PostgreSQL when the controller should be rebuildable rather than restored.

## How it works

```text
                                       GitHub  ◄── billet polls out; nothing inbound
                                          ▲
                                   ┌──────┴──────┐
                                   │    server   │  listeners · ledger · scheduler
                                   └──────┬──────┘
                                          │  nodes dial out over mTLS (plain HTTP on loopback)
          ┌───────────────┬───────────────┼───────────────┬───────────────┐
          ▼               ▼               ▼               ▼               ▼
   ┌─────────────┐ ┌─────────────┐ ┌─────────────┐ ┌─────────────┐ ┌─────────────┐
   │ firecracker │ │     tart    │ │    docker   │ │     ec2     │ │  codebuild  │
   │ Linux + KVM │ │Apple Silicon│ │   any host  │ │     AWS     │ │     AWS     │
   │ many at once│ │ many at once│ │ many at once│ │ 1 VM per job│ │  1 per job  │
   └─────────────┘ └─────────────┘ └─────────────┘ └─────────────┘ └─────────────┘
```

One binary, two roles:

1. **`billet server`** is the control plane. It creates one GitHub runner scale set per tier and reserves capacity in its ledger before it advertises a slot. When GitHub assigns a job, it chooses the machine and tells that machine's node to launch.
2. **`billet node`** runs one provider on one machine. It polls for commands and hands each guest a single-use runner registration.
3. **When GitHub reports the job done,** the node destroys the compute, and only then does the capacity come back.
4. **A control plane that restarts** re-adopts the jobs already running. Nothing billet does on its own destroys a running job.

[How billet works](https://billet.readthedocs.io/en/latest/concepts/how-it-works.html) and [Tiers and capacity](https://billet.readthedocs.io/en/latest/concepts/tiers-and-capacity.html) go deeper.

## Security

Read [Trust and isolation](https://billet.readthedocs.io/en/latest/concepts/trust-and-isolation.html) before pointing billet at anything.

- **billet is not a sandbox for untrusted code,** and says so.
- **Trust belongs to a runner pool, not to the event that started it.** Every tier is untrusted unless promoted. A trusted tier needs a workflow-restricted runner group, which billet re-checks with GitHub before every registration it mints.
- **Fork pull requests run arbitrary code on your hardware.** They are admitted only on a backend that is a real boundary with a network of its own, or, on Docker, when you accept a shared kernel for private repositories, which billet proves with GitHub before every job; [GitHub's guidance](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access) on self-hosted runners for public repositories applies.
- **The GitHub App cannot read your code.** For an organization it holds metadata read and self-hosted runners read and write; for a single repository, metadata read and repository administration read and write, the only grant GitHub offers for that. One deployment can serve several organizations and repositories, each organization through its own App and every repository of one account through one, with each token narrowed to the one repository it serves.
- **Least privilege where the platform allows it.** The control plane runs unprivileged. The Linux node runs as root because Firecracker and the Docker socket require it, and the jailer drops every VM to its own uid.
- **Caches are shared between jobs on purpose,** so do not cache secrets.
- **To report a vulnerability,** email the maintainer rather than opening an issue.

## Documentation

Everything is at [billet.readthedocs.io](https://billet.readthedocs.io/en/latest/).

- **[Get started](https://billet.readthedocs.io/en/latest/getting-started/index.html)**: from nothing to a job in fifteen minutes.
- **[Concepts](https://billet.readthedocs.io/en/latest/concepts/how-it-works.html)**: how it works, tiers and capacity, trust and isolation, sites and storage, identity and security, state and controllers.
- **[Deploying](https://billet.readthedocs.io/en/latest/deploying/choose-a-shape.html)**: choose a shape; a single host; a Firecracker host; a Mac; AWS with EC2 or CodeBuild; hybrid; PostgreSQL and active-passive controllers; reaching your hosts.
- **[Operating](https://billet.readthedocs.io/en/latest/operating/status-and-leases.html)**: status and leases, nodes, guest images, the Actions cache, upgrades (automatic by default, on Linux, macOS and PostgreSQL controllers alike, and unable to go backwards by accident), backup and recovery, draining and stopping, CA rotation, troubleshooting.
- **[Reference](https://billet.readthedocs.io/en/latest/reference/cli.html)**: every command and every configuration key, what is proven, the reference hardware, the [architecture decisions](https://billet.readthedocs.io/en/latest/reference/decisions/index.html) and the [acceptance records](https://billet.readthedocs.io/en/latest/reference/records/index.html).

Terraform modules live under [`terraform/modules`](terraform/modules/billet/README.md), the Ansible collection under [`ansible_collections/junioryono/billet`](ansible_collections/junioryono/billet/README.md), and the published Actions under [`actions/`](actions).

## Alternatives

billet is an open source, self-hosted alternative to Blacksmith. [Blacksmith](https://blacksmith.sh), [Namespace](https://namespace.so), [WarpBuild](https://warpbuild.com), [Depot](https://depot.dev) and [Actuated](https://actuated.com) are managed products. Among open-source projects, [actions-runner-controller](https://github.com/actions/actions-runner-controller) is GitHub's own and runs on Kubernetes, [terraform-aws-github-runner](https://github.com/github-aws-runners/terraform-aws-github-runner) runs runners in AWS, and [GARM](https://github.com/cloudbase/garm) manages runners across several providers. Use one of these if it fits. What billet puts in one place is one `runs-on` label across bare metal, Apple Silicon and the cloud, with failover between them and a cache at the same site, in one Apache-2.0 binary with no Kubernetes.

billet has not benchmarked any of these products. The numbers on this page compare billet's caches only with GitHub's Actions cache, a BuildKit registry cache in GHCR, and no cache. Where one of billet's designs follows an approach someone else has published, its decision record or the [upstream references](docs/reference/upstream-references.md) cite the source.

Blacksmith is a trademark of its owner. billet is not affiliated with Blacksmith.

The other product names here are trademarks of their owners, and billet is not affiliated with any of them.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). `scripts/gates/check.sh` is the gate; the skills under `.claude/skills` are the project's written-down rules.

## License

billet is Apache-2.0 ([LICENSE](LICENSE)), with one exception:

| Path | License |
|---|---|
| Everything outside `ee/` | [Apache License 2.0](LICENSE) |
| [`ee/`](ee/) | [The billet Enterprise License](ee/LICENSE): free to read, and to modify and run to develop, test or evaluate it; any other use, including running it in your own CI, needs a subscription |
| Third-party code billet carries | Its own license, kept beside it |

Nothing outside `ee/` depends on it, so the Apache-licensed build is complete on its own. Copyright 2026 Junior Yono; [NOTICE](NOTICE) is the notice a redistribution carries. The licenses cover the code, not the name: [TRADEMARKS.md](TRADEMARKS.md) says how forks, packages and services may use "billet". Apple Silicon support requires [Tart](https://tart.run), which is licensed FSL-1.1-ALv2 and is an external dependency you install yourself, like Docker or Ceph.
