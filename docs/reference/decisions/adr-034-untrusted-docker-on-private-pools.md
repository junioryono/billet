# ADR-034: Untrusted work on Docker, for private repositories only

Accepted, 2026-11-30. Issue #966.

## Context

Docker refused untrusted work outright: a container shares the host's kernel, so a job that escapes one is root on the host. A Docker deployment therefore ran only a trusted pool, which billet defines as a non-default runner group GitHub restricts to an exact list of `owner/repo/.github/workflows/file.yml@ref` entries, repeated in `billet.yaml`.

Walking the getting-started tutorial against a fresh organization on 2026-11-30 measured what that means for a first-time user. With the group restricted to `ci.yml@refs/heads/main` and the workflow triggered by `push` and `pull_request`, the push to `main` ran on billet; the same workflow's `pull_request` run and a push to another branch stayed queued, and billet was never offered them. GitHub matches the run's own ref against the list, and it refuses every form that would widen one: a PATCH naming `*.yml@refs/heads/main`, `ci.yml@refs/heads/*` or `ci.yml@refs/pull/1/merge` is an HTTP 400, and so is a workflow file that does not yet exist at the named ref. So a trusted pool can serve only the exact (workflow, branch) pairs listed, which excludes ordinary pull-request CI, and every new workflow file is an edit in two places and a restart. The product's promise, that moving a job onto billet is a change to its `runs-on` line, cannot be kept on Docker under that rule, and Docker is the backend the tutorial uses because its only prerequisite is Docker.

A personal account was worse off: GitHub has no user-scope runners, so it is served one repository at a time, and a repository has no runner groups, so every tier under one is untrusted, which Docker refused.

## Decision

**A Docker node may accept untrusted work when its operator says so.** `node.docker.untrusted_isolation: shared-kernel` is the acknowledgement, spelled as what it is; its absence refuses untrusted work exactly as before, a misspelling is a load error, and unclassified work is refused whatever the setting says. `billet init --accept-shared-kernel` writes it, beside a comment stating that a container is not a boundary, and its tiers untrusted with no runner group and no workflow list. `init` refuses the flag with a trusted pool's flags and on any other backend.

**Only for a pool GitHub keeps private.** Before it mints every registration for such a tier, the control plane reads GitHub's own setting with the App's credential: for an organization, that the tier's runner group (the default group when it names none) has `allows_public_repositories` false; for a repository target, that the repository is not public. An answer without the field is could-not-tell and refuses. It is read before every registration because an owner can tick "Allow public repositories" between two jobs, and it is read for the runner group the tier's scale set is in, by the set's id, not the group the tier names: a registration joins the set, and a group renamed after the set was made would otherwise answer for a pool the runner never enters. The server asks the same at startup and logs what it finds without refusing to start, since a config that carried such a tier before this check started, and an automatic upgrade must not stop it; `billet check` asks it and fails on a refusal, or on its own lookup GitHub could not answer, and stays advisory when GitHub cannot be reached at all, as it is for a trusted pool's group.

**What a job can reach on the network is the host's.** A container on Docker's default bridge reaches whatever the host reaches: the host's private network and, on a cloud instance, its metadata service. Measured on an EC2 host on 2026-11-30, a plain container obtained an IMDSv2 token (HTTP 200), which reads the instance's role credentials. billet does not rewrite host networking; on a cloud instance the operator sets the metadata hop limit to 1 and requires tokens (`aws ec2 modify-instance-metadata-options --instance-id <id> --http-put-response-hop-limit 1 --http-tokens required`): a bridged container is one hop further, so the token response never reaches it, and without a token IMDSv1 answers nothing (AWS's documented behaviour, not measured here: the measuring host is shared, and its settings are not this test's to change). That keeps a container from fetching a token itself; it does nothing for a job that escapes its container, which is root on the host, and runs such a node with no instance profile it would not hand to a job's author.

**A node checks it is talking to a plane that proves it.** A Docker node that accepts untrusted work refuses such a launch unless the plane it registered with speaks node-wire version 51 (`VersionPrivatePool`) or later, since an older plane mints without asking; a node minting in its own process proves the pool itself. The rule applies to every untrusted tier that names `docker` among its providers, whichever node takes the lease.

**A one-file config whose own Docker node would refuse an untrusted tier is a `billet check` refusal, not a load error.** Such a config has always loaded, and an upgrade must not stop it starting.

## Rejected

- **Making it the default.** A shared kernel for every workflow of every private repository is a decision about a host, and the operator who owns the host makes it in writing.
- **Proving privacy from billet.yaml** (a repository list, or the job's event). The pool is what GitHub assigns from, so only GitHub's setting describes who can reach it, and a job's event is not a trust class (the trust page's rule).
- **Widening the trusted pool instead.** GitHub refuses every widening form, measured above; a pool billet re-wrote before each push would still miss pull requests.
- **Steering every first-time user to Firecracker.** It is the right backend for untrusted work, and it needs KVM, Ceph and the Ansible role; a trial that needs those is not one.

## Consequences

- A Docker deployment with this setting runs every workflow, pull requests included, from the private repositories its App can see, so its `runs-on` change is the only change a workflow needs.
- A job that escapes its container is root on that node. The trust page, the tutorial and the generated config say so, and GitHub's own guidance against self-hosted runners on public repositories is enforced, not only cited.
- A personal account's private repository can run on Docker as a repository target.
- Anyone who can open a pull request in an admitted repository can reach what the Docker host reaches on the network, its cloud metadata service included unless the instance requires tokens with a hop limit of 1. The tutorial says so where it asks for the acknowledgement.
- Upgrade the control plane first: a node at this version that accepts untrusted work refuses every untrusted container launch from a plane below wire version 51, and says so.
- A tier that names `docker` and another provider is held to the private-pool rule on every node, a Firecracker one included, because the plane cannot know at registration which kind of node the next lease lands on.
- Collaborators on a private repository who could not push to its default branch can now run code on the host through a pull request; that is the same reach a GitHub-hosted runner gives them, on hardware the operator owns.
