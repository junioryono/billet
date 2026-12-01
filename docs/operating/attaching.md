# Attaching to a job

A terminal in a running job's VM, or in a failed job's VM a tier holds for a while, reaches the guest over a stream its node dials back to the control plane, so nothing listens on a node or in a guest. Only a trusted Linux Firecracker tier offers one ([ADR-032](../reference/decisions/adr-032-job-attach.md)), and what passes through it is the guest's: the job is root in its VM.

## As an operator

On a tier with `debug.attach`, run on the control plane's host:

```bash
billet jobs attach <lease>
billet jobs attach --run <run id> --job <name>
```

The job's log names its lease. `debug.hold_on_failure` keeps a failed job's VM for up to an hour to look at; `billet status` lists what is held, and `billet jobs release <lease>` ends a hold.

## As the user who triggered the job

On a tier that also sets `debug.ssh`, the person who triggered the run attempt a job ran in reaches the same terminal from anywhere that can reach the control plane's SSH gateway, with a key their GitHub account lists ([ADR-038](../reference/decisions/adr-038-ssh-attach.md)). The job's log says how:

```text
billet: the user who triggered this run can open a terminal here with a key on their GitHub account: ssh -p 2222 <lease>@ci.example.com
billet: the gateway's host key is SHA256:...
```

Who is let in, when a terminal opens (an answer is kept for a minute) and every five minutes while it is open:
- the triggering user of the run attempt the job ran in, never the run's first actor when somebody re-ran it;
- with write access to the repository now;
- never for a fork's pull request, and never for an App's account;
- holding a key listed at `github.com/<login>.keys`.

Anything that cannot be told refuses, and the gateway's log says why. A terminal only: no command, no file transfer, no port forwarding.

### Setting it up

```yaml
server:
  ssh_gateway:
    listen: 0.0.0.0:2222
    address: ci.example.com:2222
    # host_key: /etc/billet/ssh_host_ed25519_key

tiers:
  - label: billet-8vcpu
    trust: trusted
    debug:
      attach: true
      ssh: true
```

- **The port.** Open it in the control plane's firewall or security group; it is the gateway's only way in. The packaged unit grants no capability, so the port is 1024 or above. Put nothing in front of it that hides the client's address: the gateway allows four handshakes at once from one address (an IPv6 /64), and behind a proxy that hides it every user is one address.
- **The App.** The tier's target's App needs `actions: read` (which `billet github-app create` requests by default) and `metadata: read`, and `billet check` says if it lacks them.
- **The host key.** The gateway makes an ed25519 key under `identity_dir` the first time it starts, and every job's log prints its fingerprint. With two controllers, put one key at the same path on both and name it in `host_key`, or a failover changes the key users' clients have pinned.
- **The image.** The log line comes from a guest image and a node at least as new as this release; an older one prints only the operator's way in, and the gateway works all the same.

### What it costs

Naming a running job's lease reads its run attempt once for the job's life (a minute's wait when GitHub could not answer it) and the user's key page, which costs the installation nothing; a client that proves it holds a listed key also has the user's permission read, kept a minute. Nothing is read while the installation's budget is down to the reserve scheduling needs. The first attach to a job makes these reads within the handshake's thirty seconds, so when GitHub is slow it can be refused; what was read is kept, and trying again succeeds. Each terminal is one of the eight streams a node holds open for the control plane, and a VM takes at most four.
