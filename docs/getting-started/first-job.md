# Run your first job

## Check

```bash
billet check --config ~/billet.yaml
```

It proves the App's key signs a JWT GitHub accepts, that the App is installed where you said with exactly the permissions billet asked for, and, for each tier, that GitHub keeps public repositories out of its runners. It also validates the config and the state directory. It works while billet is running, so it is the first thing to run whenever something looks wrong. A line that says `verified` is a pass; one that says `REFUSED` or `FAILED` says what to change, and a `WARNING` is advice that does not stop billet.

## Start

In two terminals:

```bash
billet server --config ~/billet.yaml   # the control plane
billet node --config ~/billet.yaml     # the machine that runs jobs
```

The server registers one runner scale set per tier with GitHub; watch for `scale set ready`. The node connects to it over loopback; watch for `registered with the control plane`. Nothing listens on the network.

To keep them running across reboots, install the [Linux package](installation.md#the-linux-packages) instead and run `billet local up`, which does the same as a service ([Start and stop](../operating/draining-and-stopping.md)).

If your tiers name the toolset image (`ubuntu-2404-x64@verified`, [Two images](first-config.md#two-images)), make it now, in a third terminal, once the node has registered:

```bash
sudo billet images pull --config ~/billet.yaml
```

It downloads billet's signed guest image, turns it into a container, proves the runner in it answers and records it; `billet images refresh` takes up each week's image after that, and `billet local up` runs it daily.

## Move a workflow

Change one line:

```yaml
jobs:
  build:
    runs-on: billet-2vcpu-ubuntu-2404   # was: ubuntu-latest
```

The labels are the tiers in your `billet.yaml` (`billet status` lists them too); on an arm64 machine they end in `-arm`. Push, or open a pull request: within a minute the node logs `launched container`, the job runs, and the node logs `destroyed container`. Every job gets a fresh container.

## When a job just sits in the queue

The failure of this system is a job that waits rather than an error, so this is the section you will actually use.

- **Run `billet check`.** It names a tier GitHub cannot assign, a group that admits public repositories, or a node that would refuse the tier.
- **Check the label is exactly a tier's.** `runs-on` must match the tier's `label` (or its `runs_on`).
- **Look at the server's log.** `refused a registration for a container pool that is not proved private` means a runner group now allows public repositories, or a repository was made public; fix that, and the waiting job runs without a restart.
- **On a trusted pool, check the workflow and the branch are on the group's list.** `…/ci.yml@refs/heads/main` does not match a pull request or another branch.
- **Cancel old queued runs before retrying.** A backlog of runs that could never be assigned can keep new ones waiting.

[Troubleshooting](../operating/troubleshooting.md) has the longer list.

## Next

[Next steps](next-steps.md).
