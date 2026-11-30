# billet

[![CI](https://github.com/junioryono/billet/actions/workflows/ci.yml/badge.svg)](https://github.com/junioryono/billet/actions/workflows/ci.yml) [![Coverage](https://codecov.io/gh/junioryono/billet/branch/main/graph/badge.svg)](https://codecov.io/gh/junioryono/billet) [![Go Reference](https://pkg.go.dev/badge/github.com/junioryono/billet.svg)](https://pkg.go.dev/github.com/junioryono/billet) [![Docs](https://img.shields.io/badge/docs-billet.readthedocs.io-2980B9)](https://billet.readthedocs.io/en/latest/) [![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**Fast GitHub Actions runners on machines you own, with the cloud as fallback and caches beside the jobs.**

Run your CI on a Linux server, a Mac mini or bare metal you rent, with your own AWS account taking the jobs your hardware cannot. Once a deployment is running and its tier carries what a job needs, the job moves over by changing its label:

```diff
 jobs:
   build:
-    runs-on: ubuntu-latest
+    runs-on: billet-2vcpu
```

On Firecracker, tart and EC2, each job runs in a fresh VM that is destroyed when it ends. On Firecracker hosts and EC2, its Docker layers, images, sticky disks and `actions/cache` are served from a Ceph pool or EBS at the same site rather than across the internet. billet fills your machines first and spills the rest to EC2 under the same label, so a busy day spills to the cloud rather than waiting on your machines. With the control plane in AWS, new jobs keep going to EC2 while the office is down; a job that was running on office hardware has to be re-run. It is open source and one static binary. You run it yourself: nothing is hosted, GitHub never connects to you, and a single-box deployment accepts no connection from outside the machine.

> **Pre-alpha.** Jobs run end to end through every backend against real GitHub and AWS, but do not point release or deploy pipelines at it yet. [What is proven](https://billet.readthedocs.io/en/latest/reference/status.html) says exactly what has run for real, by backend, with dates.

## Contents

- [Why billet](#why-billet)
- [Measured](#measured)
- [Quick start](#quick-start)
- [Deployment shapes](#deployment-shapes)
- [Backends](#backends)
- [How it works](#how-it-works)
- [Security](#security)
- [Documentation](#documentation)
- [Contributing](#contributing)

## Why billet

- **Own the compute, rent the overflow.** A tier can name `[firecracker, ec2]`. The control plane fills your own machines before it buys an EC2 instance, and it picks the machine when the job is admitted. Failover under one unchanged label has completed against real GitHub and AWS.
- **macOS on the Macs you already have.** tart VMs on Apple Silicon run macOS and arm64 Linux jobs; a real Xcode build has run to `BUILD SUCCEEDED` in one. AWS CodeBuild's reserved Apple Silicon fleet runs macOS jobs too, on its own or behind your Macs under one label.
- **A fresh kernel for every job.** Firecracker microVMs under the jailer on Linux, tart VMs on a Mac and one EC2 instance per job in AWS, each destroyed when its job ends. CodeBuild runs one build per job, and its reserved Mac hosts are reused between builds, so it takes trusted work only. Docker is there for trials.
- **Caches where the jobs run.** On Firecracker hosts and EC2: guest images, sticky disks, BuildKit state, the Docker image store and `actions/cache` itself, served from a Ceph pool or EBS at the same site. Your workflows keep using `actions/cache` unchanged. tart and CodeBuild jobs do not use these caches yet.
- **See what your CI is doing.** `billet jobs stats` and `jobs wait` say where time and queueing go, `billet logs search` searches what jobs wrote to their logs across runs, `billet jobs rightsize` says which jobs are on too large or too small a machine, and `server.alerts` sends failed or slow jobs to Slack or a webhook.
- **Moving starts with one command.** `billet migrate workflows` rewrites each literal `runs-on` that names a GitHub-hosted label to the tier that matches it, keeping your YAML's formatting, reports every value it leaves for you (an expression, a matrix value, a Windows label), and can open the pull request.
- **Nothing hosted.** No SaaS, no webhook endpoint, no public IP, no tunnel. Nodes dial the control plane, the control plane dials GitHub, and that is all.

## Measured

Every figure here comes from a dated record of billet's own runs: the hardware, the method and the raw numbers are in the records linked below the table.

| What | With billet's cache | Baseline, on the same runners |
|---|---|---|
| Docker rebuild after a one-file source change (`setup-docker-builder`) | 2 to 15 s | 26 to 143 s with no cache, 19 to 56 s from a registry cache |
| Docker rebuild with nothing changed | 1 to 2 s | 27 to 142 s with no cache, 5 s from a registry cache |
| Save 1 GiB with `actions/cache` | 17.91 s | 47.51 s from GitHub's cache |
| Restore it, first and second time | 22.06 s, 4.79 s | 31.87 s, 20.60 s from GitHub's cache |

The Docker rows are medians of three series per cell for Go, Rust, Node and Python projects, on 4 vCPU guests of an EC2 m8i.4xlarge node, on 2026-11-05 ([What a Docker build's cache saves](docs/reference/records/docker-builder.md)). The cache rows are one pair of runs on billet's per-job EC2 c7i.2xlarge runners in us-west-2, on 2026-11-05, with incompressible data: the baseline tier had billet's Actions cache off, so GitHub's cache served it ([Cache parity](docs/reference/records/cache-parity.md)). Neither row is a GitHub-hosted runner. [What is proven](https://billet.readthedocs.io/en/latest/reference/status.html) lists what has and has not been run for real, backend by backend.

## Quick start

One Linux machine with Docker, a GitHub organization you own, and about fifteen minutes. (A personal account is served one repository at a time, with `--repository owner/name`, on a backend that admits untrusted work; the docs say why.)

```bash
curl -fsSL https://raw.githubusercontent.com/junioryono/billet/main/scripts/install.sh | sh

billet init --org your-org --runner-group billet-trusted \
  --workflow 'your-org/your-repo/.github/workflows/ci.yml@refs/heads/main' --config ~/billet.yaml
billet github-app create --org your-org --config ~/billet.yaml   # creates and installs the App
billet check --config ~/billet.yaml                              # proves the credential and the config

billet server --config ~/billet.yaml   # the control plane; and in a second terminal:
billet node   --config ~/billet.yaml   # the machine that runs jobs
```

Then, in a workflow:

```yaml
jobs:
  build:
    runs-on: billet-2vcpu
```

The runner group must be workflow-restricted before `init`, and the App is created in a browser. [Get started](https://billet.readthedocs.io/en/latest/getting-started/index.html) walks every step, including the one that costs an hour.

## Deployment shapes

| Goal | Control plane | Compute | Guide |
|---|---|---|---|
| Try it on one computer | `billet server` and SQLite on it | Docker on the same machine, trusted workflows only | [Single host with Docker](https://billet.readthedocs.io/en/latest/deploying/single-host-docker.html) |
| One Linux server, real isolation, a persistent cache | on the server | Firecracker guests and a Ceph pool on its disks, converged by Ansible | [A Linux Firecracker host](https://billet.readthedocs.io/en/latest/deploying/linux-firecracker-host.html) |
| macOS or arm64 Linux jobs on a Mac you own | local, on the Mac, or in AWS | tart VMs on Apple Silicon | [Run jobs on a Mac](https://billet.readthedocs.io/en/latest/deploying/mac-tart.html) |
| Everything in AWS | a small EC2 instance, SQLite on EBS | one EC2 instance per job | [AWS with EC2](https://billet.readthedocs.io/en/latest/deploying/aws-ec2.html) |
| Managed macOS in AWS | in AWS | CodeBuild on a reserved Apple Silicon fleet | [AWS with CodeBuild](https://billet.readthedocs.io/en/latest/deploying/aws-codebuild.html) |
| Owned hardware first, the cloud when it is not there | a small EC2 instance | local Firecracker, then EC2, under one label | [Hybrid](https://billet.readthedocs.io/en/latest/deploying/hybrid-owned-hardware.html) |
| Controller failover | active and passive controllers on PostgreSQL | any fleet | [PostgreSQL and active-passive](https://billet.readthedocs.io/en/latest/deploying/postgres-and-active-passive.html) |

[Choose a shape](https://billet.readthedocs.io/en/latest/deploying/choose-a-shape.html) compares them by failure domain.

## Backends

| Backend | Runs on | Boundary | Fork pull requests |
|---|---|---|---|
| `firecracker` | Linux with KVM and Ceph | a microVM under the jailer: its own kernel, chroot, uid, cgroup, seccomp | with a separate untrusted bridge |
| `tart` | Apple Silicon | a VM under Apple's hypervisor; macOS or arm64 Linux guests | with softnet isolation |
| `ec2` | AWS | one instance per job, destroyed with it | with a separate security group |
| `codebuild` | AWS | one build per job on managed hosts, Linux or Apple Silicon | refused |
| `docker` | anywhere with Docker | a container sharing the host kernel | refused |

Storage is a property of the site: a Ceph pool for Firecracker hosts, EBS snapshots with an S3 pointer for EC2. The ledger is SQLite on local disk by default, or PostgreSQL when the controller should be rebuildable rather than restored.

## How it works

```text
                 GitHub  ◄── outbound long-poll only; nothing inbound
                    ▲
              ┌─────┴──────┐
              │   server   │   scale-set listeners · capacity ledger · scheduler
              └─────┬──────┘
                    │  nodes dial OUT over mTLS (plain HTTP on loopback)
        ┌───────────┼──────────────┬───────────────┐
        ▼           ▼              ▼               ▼
   ┌──────────┐ ┌──────────┐ ┌───────────┐ ┌────────────┐
   │bare metal│ │ Apple Si │ │    EC2    │ │  CodeBuild │
   │firecracker│ │   tart   │ │ per job   │ │  per job   │
   └──────────┘ └──────────┘ └───────────┘ └────────────┘
```

One binary, two roles. `billet server` creates one GitHub runner scale set per tier, reserves capacity in its ledger before it advertises a slot, accepts a job, chooses the machine, and tells that machine's node to launch. `billet node` runs one provider, polls for commands, and hands each guest a single-use runner registration off argv. When GitHub reports completion the node destroys the compute and the capacity comes back, and only then. A control plane that restarts re-adopts the jobs already running; nothing billet does on its own destroys a running job. [How billet works](https://billet.readthedocs.io/en/latest/concepts/how-it-works.html) and [Tiers and capacity](https://billet.readthedocs.io/en/latest/concepts/tiers-and-capacity.html) go deeper.

## Security

billet is not a sandbox for untrusted code, and says so. Trust belongs to a runner pool, not to the event that scaled it up: every tier is untrusted unless promoted, and a trusted tier requires a workflow-restricted runner group that billet re-checks against GitHub before every registration it mints. Fork pull requests get arbitrary code execution on your hardware and are admitted only on a backend that is a real boundary with a network of its own; [GitHub's own guidance](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access) against self-hosted runners on public repositories applies. The App billet creates holds two permissions (metadata read, organization self-hosted runners read and write; for a repository target, metadata read and repository administration read and write, the only grant GitHub offers for the job) and cannot read your code. One deployment can serve several organizations and repositories, each through its own App. The control plane runs unprivileged; the Linux node runs as root because Firecracker and the Docker socket require it, and the jailer drops every VM to its own uid. Caches are a deliberate cross-job channel, so do not cache secrets. Read [Trust and isolation](https://billet.readthedocs.io/en/latest/concepts/trust-and-isolation.html) before pointing billet at anything. To report a vulnerability, email the maintainer rather than opening an issue.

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
