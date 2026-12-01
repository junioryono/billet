# Single host with Docker

One machine running both roles with the Docker backend. This is the [Get started](../getting-started/index.md) tutorial made persistent: the same GitHub-side steps, then the systemd units instead of two terminals.

## What it is for

Every workflow of your private repositories, pull requests included, on a machine you already have. A container shares the host kernel, so billet runs untrusted work here only when you accept that (`--accept-shared-kernel`, which writes `node.docker.untrusted_isolation: shared-kernel`), and only for a pool GitHub proves private before every job ([ADR-034](../reference/decisions/adr-034-untrusted-docker-on-private-pools.md)). A public repository's fork pull request needs [a Firecracker host](linux-firecracker-host.md), [a Mac](mac-tart.md) or [EC2](aws-ec2.md); a [trusted pool](../getting-started/github-side.md#run-only-workflows-you-list) runs only the workflows you list.

## Steps

1. Install the package ([Installation](../getting-started/installation.md)). It creates the `billet` account, `/etc/billet`, `/var/lib/billet`, the units, and a config template it does not start.
2. Generate the config with the packaged paths:

   ```bash
   sudo -H -u billet billet init --profile local-service \
     --org your-org --accept-shared-kernel
   ```

3. Create the App. The private key must land somewhere the service user can write; `/etc/billet` is root-owned:

   ```bash
   sudo -H -u billet billet github-app create --org your-org \
     --key-path /var/lib/billet/app-private-key.pem --config /etc/billet/billet.yaml
   ```

4. Check and start:

   ```bash
   sudo -H -u billet billet check --config /etc/billet/billet.yaml
   sudo billet local up
   ```

   `billet local up` runs `billet check`, starts the server, then the node, proves each held its process, and only then enables the units. It refuses to start a control plane on an organization until the App has been verified, refuses to touch an active service, and writes no unit files itself.

5. `billet status` lists the tiers; point `runs-on` at one.

## The hosted runner's toolset

To run workflows written for GitHub's `ubuntu-24.04` unchanged, give the tiers billet's toolset image ([Two images](../getting-started/first-config.md#two-images), [ADR-037](../reference/decisions/adr-037-docker-tier-runs-the-guest-image.md)): add `--image ubuntu-2404-x64@verified` (or `-arm64`) to step 2, and after step 4, once the node has registered, make it:

```bash
sudo billet images pull --config /etc/billet/billet.yaml
```

`billet local up` enables `billet-images-refresh.timer`, which takes up each week's image and keeps two. Measured on 2026-11-30 ([the record](../reference/records/docker-toolset-image.md)): a pull downloads about 15 GiB, stages an 80 GiB sparse file, and used about 146 GB at its peak; docker then holds each image in about 70 GB of containerd's store. Leave room for the two images a refresh keeps and a pull beside them. `images.accept` in the config installs the components the image leaves out, in a container, before the image is recorded ([Guest images](../operating/guest-images.md#on-a-docker-node)).

## What to know about this shape

- **`billet-node` is root on that host.** It joins the `docker` group, and anything that can reach a rootful Docker socket can start a privileged container. Prefer rootless Docker where the workload allows it.
- **The machine is the deployment.** Power, network, controller, compute and state fail together. Back it up ([Backup, restore and recover](../operating/backup-restore-recover.md)) and enable the daily timer: `systemctl enable --now billet-backup.timer`.
- **`billet local down` is a drain that then stops**: it seals admission, waits for running work with no default time limit, stops the node, stops the server, disables both. `billet local uninstall` is that plus forgetting the services, leaving the data.
- **It is not repeatable by hand.** The same deployment converged by Ansible, so the next machine and the next upgrade are one command, is the collection's [single-host-docker example](https://github.com/billet-dev/billet/tree/main/ansible_collections/junioryono/billet/examples/single-host-docker).
