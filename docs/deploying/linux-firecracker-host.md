# A Linux Firecracker host

One job, one microVM, on a host with `/dev/kvm`: bare metal, or a virtual machine given nested virtualisation, such as an EC2 type launched with it. Every guest boots its own kernel under the jailer (chrooted, dropped to its own unprivileged uid, in a cgroup, under seccomp), from a copy-on-write clone of a golden image that lives in a Ceph pool on the host's own disks, and is destroyed with the job. A guest boots, takes its registration and runs a container in about ten seconds.

## What the host needs

- Linux with `/dev/kvm`: hardware you control, an EC2 `.metal` instance, or an EC2 nested-virtualisation type (C, M or R 7i or 8i and their variants, Intel only) launched with `--cpu-options NestedVirtualization=enabled`, without which it has no `/dev/kvm`. [Bare metal or a nested type](#bare-metal-or-a-nested-type) below says how to choose. The [reference host](../reference/reference-hardware.md) is what every other number in these docs is measured against.
- Firecracker and the jailer, installed as a versioned binary behind a stable symlink.
- A Ceph cluster the node can map RBD images from, with two pools (images and caches) and clone v2 enabled: `ceph osd set-require-min-compat-client mimic`. `billet check` refuses a cluster still cloning the old way, because a cache generation any running job holds would be undeletable there ([ADR-003](../reference/decisions/adr-003-ceph-rbd.md)).
- Two bridges: one for trusted guests, and a separate `untrusted_bridge` for fork pull requests that cannot reach the host, private networks, link-local addresses or the Ceph cluster. A microVM isolates the kernel, not the network.
- A guest kernel and a pulled guest image ([Guest images](../operating/guest-images.md)).

## Bare metal or a nested type

A nested-virtualisation EC2 type runs Firecracker as a metal host does: the jailer, the restore, the uniqueness barrier and every guest port behave the same. Launch it with `--cpu-options NestedVirtualization=enabled`, or it has no `/dev/kvm`.

- **The node reads its type from its own firmware tables.** For a type a dated probe measured, it holds back what that type's host was measured to hold for itself (its single-OSD Ceph, the node, the kernel's own). `billet init` writes the same numbers into the node's config.
- **An unprobed nested type is not refused:** `billet check` warns that its overhead is not known.

Measured on 2026-12-05 on one CPU, nested against metal ([the record](../reference/records/bare-metal-hosts.md), and [ADR-030](../reference/decisions/adr-030-rented-bare-metal-pool.md#choosing-metal-or-a-probed-nested-type) for the choice):
- **A CI job:** a Docker build and a Go test run in a 2 vCPU guest took about 14% longer on a nested `m8id.4xlarge` than on an `m8id.metal-48xl`, and a fifth to a third longer on a nested `xlarge`, where the host's own Ceph shares its 4 vCPU.
- **A browser session:** it reached a usable CDP endpoint in 7.1 to 7.4 s on a quiet nested `m8id.4xlarge`.
- **The smallest size** is an `xlarge`: it offers 3 vCPU and 10 GiB once its host's share is held back, one 2 vCPU, 8 GiB job.

Choose a nested type for a small host, or one rented and released with demand; choose `.metal` for many steady jobs, the fastest job, or arm64.

**Give a nested host fast disks** for its OSD and the image staging. Its `d` variant's instance store is best. At gp3's default 125 MB/s the guest image's first pull ran past an hour.

## Use the Ansible role

`junioryono.billet.host` turns an installed Linux machine into a control plane and Firecracker compute host over SSH, and it is the only supported way to build one repeatably. It converges the billet binary, the service account, the units, verified Firecracker binaries, the Ceph client (or, when you explicitly name the monitor address and every disk it may consume, a single-host bootstrap), the guest networks and their firewall policy, the configuration, `billet check`, and transactional host upgrades. It can enable the server and node independently, refuses to start either before `billet check` passes, and never replaces an existing App key implicitly.

You supply what it cannot safely guess:

| Variable | What it is |
|---|---|
| `billet_version` or `billet_binary_src` | an exact release the host fetches and verifies, or a binary you built; `latest` is refused |
| `billet_config` | the whole `billet.yaml`, which `billet init --provider firecracker --emit ansible` prints for you |
| `billet_github_private_key_src` | the App key created by `billet github-app create` |
| `billet_networks`, `billet_guest_dns_servers`, `billet_guest_dns_cache_size`, `billet_guest_dns_forward_max` | the bridges, what guests may reach, and how much the bridge's resolver holds and forwards; the defaults suit a compute host behind one shared uplink (see [the shared-uplink record](../reference/records/shared-uplink.md)) |
| `billet_uplink_shaping`, `billet_uplink_max_up_mbit`, `billet_uplink_max_down_mbit` | on by default: keeps the host's traffic from filling its site's internet line, finding the line itself with no rate to configure; `false` turns it off; the two maximums (Mbit/s, 0 for none, the default) are an optional ceiling that nothing needs (see below) |
| `billet_ceph_*` | client credentials, or the explicit bootstrap facts |
| `billet_ledger_volume_id` | on AWS, the module's ledger volume, mounted fail-closed |
| `billet_firecracker_version` and checksums | the Firecracker release to install |

`billet join` ([One command on each machine](../operating/nodes.md#one-command-on-each-machine)) does not prepare a Firecracker host: on Linux it verifies `/dev/kvm`, `firecracker`, `jailer` and the `billet` account and refuses with this role as the fix, because the Ceph client, the bridges and the jailer's setup are the role's. The role also renders the host's `billet.yaml` from the inventory, so on a host it converges the converge is the join: `billet join` stops at the generation there, because `billet init` leaves a file it did not write alone. When the control plane's config is the role's too, `billet join accept` prints the node's half as inventory changes rather than editing the rendered file.

The collection's [README](https://github.com/billet-dev/billet/blob/main/ansible_collections/junioryono/billet/README.md) documents every variable and the [firecracker-host example](https://github.com/billet-dev/billet/tree/main/ansible_collections/junioryono/billet/examples/firecracker-host) is a complete inventory. The first converge against a fresh machine is the documented first step (`--check --diff`, then apply).

## The config

```yaml
node:
  provider: firecracker
  site: home
  state_dir: /var/lib/billet/node
  firecracker:
    binary_path: /usr/local/bin/firecracker
    jailer_path: /usr/local/bin/jailer
    kernel_image: /var/lib/billet/kernels/vmlinux-…     # fallback; a pulled generation boots its own
    bridge: br-billet
    untrusted_bridge: br-billet-untrusted
  ceph:
    conf_path: /etc/ceph/ceph.conf
    user: billet              # never admin
    keyring_path: /etc/ceph/ceph.client.billet.keyring
    image_pool: billet-images
    cache_pool: billet-cache
  cache:
    listen: 10.200.0.1:7719   # the guest-facing cache endpoint, on the bridge

sites:
  - name: home
    store: ceph

tiers:
  - label: billet-8vcpu-ubuntu-2404
    provider: firecracker
    trust: untrusted
    vcpu: 8
    memory: 32GiB
    disk: 160GiB
    image: ubuntu-2404-x64@verified
    cache_scope:              # the repository this pool's caches belong to
      owner: acme
      repository: api
```

With a repository scope, an untrusted tier gets every cache a Firecracker node serves (the Docker store, sticky disks, the Actions cache, the Git mirror, Bazel and Buck2, and Go) and publishes only what a job GitHub proves ran on `acme/api`'s default branch wrote, which needs the App's `actions: read`. [Build caches](../operating/build-caches.md) has each cache and how to turn it off.

`node.ceph` is a sibling of `node.firecracker` rather than a field inside it, because two hosts in one place map the same pools. `node.ceph.user` defaults to `billet` and `admin` is refused, since an admin key can delete a pool. `image: …@verified` resolves to the newest generation proved to boot, so a fleet takes up a new image with no config edit; `disk` grows the job's clone before boot and the golden image stays small.

## Images

```bash
billet images pull ubuntu-2404-x64          # signed manifest, staged and verified, then imported
billet images verify ubuntu-2404-x64@<gen>  # boot one, make the guest prove it, record it
billet images list
```

A pull verifies the manifest's Sigstore signature against billet's publication workflow before parsing it, checks every asset against the digests the manifest names, stages and verifies on disk before importing into the cluster, and installs the paired kernel durably before publishing the generation. [Guest images](../operating/guest-images.md) covers promotion, the kernel pair, reaping and the runner-release deadline.

**Decide which of the image's left-out components to accept, before the first pull.** Five parts of GitHub's runner image (the Android SDK, the CodeQL bundle, Firefox, Google Chrome and Microsoft Edge) come under licenses that forbid billet redistributing them, so billet's published image is to leave them out. A deployment installs the ones it names in `images.accept`, and naming one accepts its license. Anything not named is missing from every generation completed from billet's published image, so to boot the same image GitHub's hosted `ubuntu-24.04` runner does, accept all five if you agree to their licenses: `accept: [android-sdk, codeql, firefox, google-chrome, microsoft-edge]` ([Guest images](../operating/guest-images.md#accept-the-licensed-image-components-linux)). `billet init` writes the list empty, with each name and its license link above it, and nothing is installed unless you name it. Write it in the control plane's file and every node takes it up when it registers. A node's first pull, before it has ever registered, installs only the image's kernel and imports nothing; point `node.firecracker.kernel_image` at the kernel it names, start the node, and once it has registered run `billet images pull --verify` again, or let the refresh timer, to import, complete and promote the image. A pull installs the accepted components in a microVM before it imports the image, so a tier never boots an image that lacks one. A node behind a firewall needs the vendors' download hosts. Images built before billet's build began leaving them out still carry all five. [Components the image leaves out](../operating/guest-images.md#components-the-image-leaves-out) has what each one is, what a job lacks without it, and the hosts.

## Two nodes at one site

A second Linux host at the same site maps the same pools, reuses the generations the first one published, and takes overflow under the same label. That sharing is the whole reason Ceph replaced ZFS, and it was proved on real hosts: two nodes at one site reuse one generation, a second site starts cold, and the same label falls back across sites ([Site acceptance](../reference/records/site-acceptance.md)). Give each host its own node name and its own certificate ([Adding and removing nodes](../operating/nodes.md)).

## Sharing a site's internet line

A node shares its site's internet line with whoever else is there. A fleet of guests pulls images and caches in bursts at whatever the line carries, and a residential or office gateway holds one queue for everybody: while it is full, a call stutters and a game lags. Measured at the reference deployment on a 500 Mbit/s line, the node moving 378 Mbit/s down and 180 up gave 2.5% loss and latency from 7 to 29 ms to every device at the site.

The role runs [`billet uplink shape`](../reference/cli.md) as `billet-uplink.service` on every host unless `billet_uplink_shaping: false`. It shapes the default route's interface with CAKE in both directions. Twice a second it measures the round trip to public reflectors and to the default route's gateway, which of the reflectors' probes the line lost, and what the host is moving each way. When the round trip rises well above its idle baseline, the gateway stalls, or the line starts losing the reflectors' probes, while one direction is busy, that direction is cut to below what it was moving, and what it was moving is kept as where the line was found full. While a direction runs at its rate with no queue and no loss the rate climbs: quickly back to nine tenths of where the line was found full, and from there only by two percent every ten seconds, and only while CAKE rather than the line is what holds its traffic back. A cut takes what a direction moved as the line only when that direction was filling it, moving at least half its rate and a twentieth of the other direction: an upload carrying a download's acknowledgements is cut with the download but keeps the line it found. A gateway that queues when the line is full shows it as latency; one that drops instead barely moves the latency, and is found only by overrunning it until the loss shows (on 2026-10-14 a shaper that started each run at the interface's speed and read latency alone let a node send up to 888 Mbit/s into a 500 Mbit/s line for three hours with no cut while a laptop behind the same gateway lost its connections). The slow climb near the line is what keeps such an overrun to the seconds the loss takes to show, now and then, rather than at every climb, and a host with nothing learned starts each direction at 25 Mbit/s rather than at the interface's speed. What it learned, each direction's rate and where it found the line, is kept under `/var/lib/billet-uplink` and resumed as it was after a restart and a reboot alike, no higher than nine tenths of the line found, so neither an upgrade nor a power cut starts the line over. There is no line speed to look up and nothing to retune when the line changes: a line that got faster is climbed into, slowly, and one that got slower is cut to at once, and on a line as fast as the interface the host climbs to the interface's speed within a minute and is never cut. A round with no measured delay never raises a rate, and one in which no reflector is counted any more (none has answered for ten seconds) neither cuts nor raises. `billet_uplink_max_up_mbit` and `billet_uplink_max_down_mbit` remain for a site that wants a host held further below its line than the shaper holds it; nothing needs them. It never replaces traffic policy it did not install: the role enables the unit only where `billet uplink check` passes (a kernel with CAKE and IFB, and no root or ingress qdisc of somebody else's on the interface), and says why when it does not. Its decisions are in the unit's journal (`journalctl -u billet-uplink`): every cut, and every five minutes a report of the rate it holds, the line it found, what the host moved and what the line showed, so a quiet day still says where the line was held. A rate set by hand with `tc` lasts only until the shaper's next change in either direction, which sets both from its own state; set a ceiling instead. [The shared-uplink record](../reference/records/shared-uplink.md) has the measurements.

## What a node costs the host

`billet-node` runs as root: Firecracker needs TAP devices, block-device nodes, cgroups, chroots and the ability to signal a VMM after proving the pid still names that microVM. The jailer drops every VMM to its own uid before Firecracker reads anything the guest controls. The unit keeps `ProtectSystem=strict` with only `/srv/jailer`, the state directory and the runtime directory writable. A guest's root disk grows per job to the tier's `disk`; the cache reserves five hot-attach slots per guest.
