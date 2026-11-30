# Configure

One command writes a `billet.yaml` that runs as it is.

For an organization:

```bash
billet init --org your-org --accept-shared-kernel --config ~/billet.yaml
```

For one private repository of a personal account (or of an organization):

```bash
billet init --repository you/your-repo --accept-shared-kernel --config ~/billet.yaml
```

`--accept-shared-kernel` is you agreeing that jobs from your private repositories run in containers that share this machine's kernel ([what that means](index.md#what-you-are-agreeing-to)). Without it, or [a trusted pool's](github-side.md#run-only-workflows-you-list) `--runner-group` and `--workflow`, `init` stops and asks you to choose.

`init` measures the machine and leaves room for the kernel, Docker and your shell, then writes one runner size per rung of 2, 4 and 8 vCPUs that fits. It prints what it measured and the next three commands.

## What the file says

On the 16-vCPU, 31 GiB machine this was walked on:

```yaml
server:
  listen: 127.0.0.1:7717        # loopback: the two processes talk over plain HTTP
  state_dir: ~/.config/billet/server
  max_vcpu: 14                  # what billet may use: the machine minus headroom
  max_memory: 26GiB

github:
  org: your-org
  app_id: 0                     # filled in by the next step
  installation_id: 0
  private_key_path: ~/.config/billet/app-private-key.pem

node:
  server_addr: 127.0.0.1:7717
  provider: docker
  state_dir: ~/.config/billet/node
  docker:
    untrusted_isolation: shared-kernel   # what --accept-shared-kernel wrote

tiers:
  - label: billet-2vcpu-ubuntu-2404      # the runs-on value
    provider: docker
    vcpu: 2
    memory: 8GiB
    image: ghcr.io/actions/actions-runner:latest
    arch: x64                            # this machine's; arm64 on an arm64 one
    trust: untrusted
  - label: billet-4vcpu-ubuntu-2404
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ghcr.io/actions/actions-runner:latest
    arch: x64
    trust: untrusted
```

A `server` block for the control plane, a `github` block for the App, a `node` block for this machine as the one that runs jobs, and `tiers`, where each tier is one `runs-on` label. A label reads the way GitHub's own do: size, then OS and release (`billet-4vcpu-ubuntu-2404`), with `-arm` on an arm64 machine, where `arch:` says `arm64`. [Configuration](../reference/configuration.md) documents every key.

**The image is GitHub's runner and not GitHub's whole toolset.** `ghcr.io/actions/actions-runner` is the runner on Ubuntu 24.04. Tools a hosted runner has preinstalled (JDKs, browsers, the tool cache) arrive through their `setup-*` actions, which download them on first use; `actions/setup-node`, `setup-python` and the rest work unchanged. A container cannot run `docker build` inside a job. A [Firecracker host](../deploying/linux-firecracker-host.md) boots GitHub's full toolset image and can.

## Two rules about the file

**Re-running `init` never overwrites what you changed.** When the file differs from what `init` would write now, it writes `billet.yaml.new` beside it for you to compare; `--force` overwrites. `billet github-app create`, the next step, is the one command that edits the file, and only its `github:` block.

**`--config` is not optional.** billet never reads a `billet.yaml` from the working directory. Without the flag it reads your user config directory; `billet check -h` prints the path.

## Next

[Connect GitHub](github-side.md).
