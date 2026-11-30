# Get started

billet runs your GitHub Actions jobs on a machine you control. This tutorial takes one Linux machine with Docker from nothing to your existing workflow running on it, and the only change to the workflow is its `runs-on` line. It takes about fifteen minutes.

Every step below was walked on 2026-11-30 on a fresh Ubuntu 24.04 machine, against a brand-new organization and against a private repository of a personal account.

## What you need

- **A Linux machine with Docker** that you can reach a shell on. A laptop is fine. Run `docker ps` first: billet does not install Docker, and a daemon your user cannot reach only shows up when `billet node` starts.
- **A GitHub organization you own, or a private repository of your own.** For an organization you need to be an owner, because you will install a GitHub App on it. A personal account is served one repository at a time.
- **A browser.** Creating billet's GitHub App happens in a browser and calls back to the machine on `127.0.0.1`. If the machine is remote, forward the port first: `ssh -L 8765:127.0.0.1:8765 <host>`.

## The steps

| Step | Time | What you will have |
|---|---|---|
| [Install](installation.md) | 1 min | the `billet` binary |
| [Configure](first-config.md) | 1 min | a `billet.yaml` for this machine |
| [Connect GitHub](github-side.md) | 3 min | a GitHub App billet created and installed for itself |
| [Run your first job](first-job.md) | 5 min | your workflow, running on this machine |
| [Next steps](next-steps.md) | 1 min | where to go for a real deployment |

## What you are agreeing to

This tutorial runs jobs in Docker containers, and a container shares the machine's kernel: a job that escapes its container is root on the machine. billet accepts that only when you say so (`--accept-shared-kernel`), and only for **private** repositories. Before every job it checks with GitHub that no public repository can reach these runners, and refuses the job otherwise. Anyone who can push to one of your private repositories, or open a pull request in it, can run code on this machine and reach whatever it reaches on the network. On a cloud instance that includes its metadata service and the credentials of its role: on AWS, set the instance's metadata hop limit to 1 (`aws ec2 modify-instance-metadata-options --instance-id <id> --http-put-response-hop-limit 1 --http-tokens required`), which keeps a container from fetching a metadata token, and give the instance no role you would not hand to a job's author.

When that is not acceptable, two other shapes exist: [a Firecracker host](../deploying/linux-firecracker-host.md) gives every job its own kernel, and a [trusted pool](github-side.md#run-only-workflows-you-list) runs only the workflows you list, on the branches you list.

## What this is not

One machine running both of billet's roles is the simplest shape and the right place to start. It is not highly available: the machine is the deployment. When you outgrow it, [Choose a shape](../deploying/choose-a-shape.md) covers a control plane on its own machine with nodes dialling in over mTLS, a Mac, and cloud fallback.
