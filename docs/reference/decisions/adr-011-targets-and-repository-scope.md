# ADR-011: One control plane, several GitHub targets, and repository scope

## Status

Accepted. Implemented.

## Context

A deployment served exactly one GitHub organization. The `github:` block was the one credential, the scale-set client was built from `https://github.com/<org>`, and every tier hung off it. GitHub never shares self-hosted runners across owners, and a personal account cannot own runners at all (GitHub has repository, organization and enterprise scopes and no user scope), so a fleet that should also run the CI of a repository owned by a personal account, or of a second organization, needed a second deployment: a second control plane, a second state directory, a second CA, and a second set of hosts, because the packaging and the Ansible host role name `billet-server.service` and `billet-node.service` and one deployment per host. The motivating case is billet's own workflows running on a consumer's fleet, which is both the largest continuous acceptance test billet could have and impossible as things stood.

Two facts made repository scope cheap to add and expensive to get wrong. The vendored `actions/scaleset` client already parses a two-segment configuration URL as repository scope and registers at `/repos/{owner}/{repo}/actions/runners/registration-token`; billet refused the `/` in `github.org` precisely because of that. And the permission GitHub requires to register a repository's runners is the repository permission `administration: write`, which is far broader than the organization permission billet asks for, and billet refuses an App holding a permission it did not request.

## Decision

### A target is an organization or a repository, with one App credential each

A deployment declares one or more **targets**. `github:` stays valid and is the target named `default`; further targets are a `targets:` list, each `{name, org | repository, app_id, client_id, installation_id, private_key_path}`. The `github:` block is required whenever `targets:` is written and is always the first target: the archive, the identity store and the host role key that target by the name `default`, and a first target found by position would move its credential on a reorder or a rename. A `targets[]` entry named `default` is refused as a second spelling of the block, and two targets may not name one key file. Every tier belongs to exactly one target: `tiers[].target` defaults to the only target and is required when there are several, so adding a second target to a deployment is an explicit edit of every tier rather than a guess about which owner a label belongs to.

One control plane, one ledger, one node fleet, one CA and one deployment identity serve all of them. What is per target is the credential and what the credential reaches: one scale-set client, one message session per tier, one runner-group policy client for an organization, one App private key. A node never sees the difference; the plane resolves the tier's target when it mints a registration, and the trusted-runner-group check a node asks for carries the tier's label from wire version 21, so the plane can answer for the right owner on a deployment with several.

### A target's GitHub path is its identity on the wire and in the ledger

`owner` for an organization, `owner/name` for a repository. It is the configuration URL the client registers through and the value in the scale-set ledger's `org` column, so there is no migration: existing rows keep the organization, repository rows carry the path, and renaming a target in the config does not orphan a record. The target's `name` is a label for the operator and for the archive, never an identity GitHub sees.

### Repository targets are untrusted-only

A trusted tier is a non-default runner group GitHub restricts to an exact set of workflows, re-checked before every registration billet mints. A repository has no runner groups, so nothing on GitHub's side can restrict a pool there. Config refuses `trusted: true`, `runner_group`, `workflows` and `intercept` under a repository target with that reason, and the control plane refuses the same at startup through the target's client. A backend that admits only trusted work (docker) therefore cannot serve a repository target, and `billet init` says so rather than sending the operator to create a runner group GitHub has nowhere to put.

### The App permission set is chosen by scope, and repository scope is the wider grant

An organization target's App holds `metadata: read` and `organization_self_hosted_runners: write`. A repository target's App holds `metadata: read` and `administration: write`, because that is the only permission GitHub offers for registering a repository's runners. `billet github-app create --repository` discloses it as the wider grant it is, and states what billet never uses it for: the repository's settings, its collaborators, its branch protection. The installation is verified against the set for its scope, in both directions, so an organization App cannot be pointed at a repository or the reverse. Installing on **only the selected repository** rather than every repository the account owns is the operator's choice in GitHub's installation form, and the getting-started text says to make it.

### The manifest form follows the owner's account type

A personal account's App is created at `https://github.com/settings/apps/new`; an organization's at `/organizations/{org}/settings/apps/new`. `github-app create` resolves the owner's type through the public `GET /users/{owner}` before the browser opens, because a lookup that fails costs nothing while a manifest posted to the wrong form costs an App.

### Personal accounts are served one repository at a time

There is no `owner/*` expander. It would need `metadata: read` on every repository the account owns and would register runners on repositories nobody asked for. A target names one repository; a second repository is a second target, served since 2026-11-30 by the App the first holds (the amendment below).

### The archive, the identity store and the host role carry one key per App

`billet local backup` captures every App's key, once, under the all-or-none rule (archive schema 3; a schema 2 archive reads as the single target `default`), and restore and recover install each. A store-backed identity keeps the `default` target's key at the parameter it always had and a further target's at `github-app-key-<name>`. The Ansible host role installs each further target's key at `/etc/billet/app-private-key-<name>.pem` under the same owned-versus-foreign rule as the first, from `billet_github_target_key_srcs`.

## Measured

Against a private repository under a personal account on 2026-09-04, through `billet github-app create --repository`, `billet check`, the opt-in `TestLiveRepositoryScope` and `billet server --dry-run`:

- The manifest flow landed on the personal-account form (`/settings/apps/manifest`), created the App, and installed it on the one selected repository; the installation reported account type `User` with exactly `administration: write` and `metadata: read`.
- The Actions service answers the vendored client's runner-group lookup at repository scope: `_apis/runtime/runnergroups/?groupName=default` returned one group, id 1, named `Default`, `isDefaultGroup: true`. So `EnsureScaleSet`, `Describe` and `DeleteScaleSet` need no repository branch; the one rule added is that a tier naming any other group on a repository target is refused before the service is asked.
- The scale set was created in that group, described with its label, a message session opened and closed with zeroed statistics, and the set deleted and proved absent. `billet server --dry-run` registered through `/repos/{owner}/{repo}/actions/runners/registration-token`, created the set and long-polled its session; `billet teardown --all` deleted it.

Nothing has yet run a job on a repository-scoped tier of a real fleet; that is Stage 6 of the issue and belongs to the consumer's rollout.

## Consequences

- An existing config is unchanged: `github:` is the `default` target and a single tier needs no `target`. Adding a target is additive.
- The node wire moves to version 21 for the tier on the trusted-runner-group request; an older node on a one-target plane is answered as before, and on a several-target plane its untargeted request is refused naming the version.
- A repository target's App is a broader credential than an organization's, held on the same host as the others. The trade is stated at creation and in the concepts pages; there is no narrower permission to ask for.
- `billet init --repository` cannot generate a docker trial, and says why; docker stays the organization-only backend.

## Alternatives considered

- **Repository scope plus a second deployment per target.** Rejected: it needs a second control plane and a second node host per extra target, or templated systemd units across packaging, lifecycle, backup and the role, which is as large as multi-target and worth less, since the second deployment cannot share the fleet.
- **A per-target column on the scale-set record.** Rejected: the GitHub path already identifies the owner, and a name that can be edited in config is the wrong key for a record about a remote object.
- **Resolving the trusted-runner-group request by group name alone on an old node.** Kept only where it is unambiguous: a one-target plane. Two organizations can each have a group of the same name, so on several targets an untargeted request is refused rather than guessed.
- **An `owner/*` target for a personal account.** Rejected, above.

## Amendment, 2026-11-30: one App serves several repositories of one account (#978)

The getting-started walk of 2026-11-30 (#966) served a second private repository of a personal account, and doing so meant creating and installing a second App, with a second one-time key to back up. GitHub installs an App on an account once, on whichever of its repositories the installation selects, so one App can serve every repository target of an account.

**A further repository names the App another target holds.** A `targets:` entry writes `app: <target>` and no `app_id`, `client_id`, `installation_id` or `private_key_path`; `GitHubTargets` resolves those from the holder, and `KeyName` keys a store parameter by the holder, so one App is one key everywhere a key is named. The holder and the entry are repositories of one owner, compared without case, and the holder holds its own App: no chains, and the `github` block always holds its own, so the archive's default entry always exists. An organization's App holds the organization's permission set and is never shared with a repository. Every per-target rule stays: each repository is verified on its own (installed, the one installation, the permission set), keeps its own scale set and its own refusal if made public, and a repository the installation does not select is refused.

**Every token billet mints for a repository target reaches that repository alone.** The vendored scale-set client mints for the whole installation, so a key-holding repository target's client is now handed billet's own token source, narrowed with `repositories: [name]`, through the placeholder hook a broker's deployment already used (ADR-025); the policy client's key-built tokens are narrowed the same way. This holds whether or not the App is shared, because an operator may have installed it on more repositories than billet serves. Its permissions are what the installation holds, which is what lets a deployment read GitHub's job records with the `actions: read` no tier asked for, except where the App's installation holds `actions: write` for another target's re-runs and this target re-runs nothing: there its tokens ask for billet's permissions with `actions: read` (`app.KeyTokenScope`), a narrowing GitHub grants because the installation was verified to hold exactly write. Asking for less anywhere else could ask for a permission the installation lacks, which fails the mint. The source asks GitHub again, up to four times, after a mint GitHub could not answer, because the vendored client's mint went through retryablehttp and a control plane's startup fails on the first registration it cannot make. An organization target is unchanged.

**What the grant reaches.** `administration: write` reaches exactly the repositories an installation selects, so adding a repository to an App widens it to that repository, which an App of its own would hold there anyway. One installation is one grant, so `billet check` verifies it for the most any target the App serves needs (`app.InstallationActionsAccessOf`); a target's tokens never carry a write another target's re-runs put on the installation. They may carry an `actions: read` the target does not need, which is billet's default for every App it creates. A repository target's scale-set client now signs with `app_id`, so `billet check` no longer qualifies a healthy report by a `client_id` it does not use.

**`github-app create` shares rather than creates.** For a further repository of an owner the config holds exactly one such App for, it creates nothing and spends no key. It proves the App live, renders and loads the whole edit first (writing `target:` on a tier that named none, because a second target would leave it naming none of two), reads the repository's installation over the App's own authenticated API, and when the repository is not there, sends the operator to the installation's settings page, because only the installing account can change which repositories an installation selects, then waits for GitHub to report it. `--app NAME` chooses among several, and `--new-app` creates another as before. It refuses to replace an App other targets share, which would leave them on an App installed on none of their repositories, and to move a sharer from one App to another. The archive carries one key per App: a sharing target is not a further target of it, its schema is unchanged, and a restore refuses an archive whose own key for a target the config now serves with another App would have nowhere to go. The host role gives a sharing entry no key fact and refuses a key passed for it.

**Measured on 2026-11-30** against three private repositories of a personal account, through `billet github-app create`, `billet check` and the opt-in `TestLiveOneAppServesTwoRepositories`:

- `github-app create --repository` for the first repository created the App on the personal-account manifest form (after GitHub's own sudo-mode confirmation, which only the account holder can give) and installed it on that one repository with "Only select repositories".
- `github-app create --repository <second> --target <name>` created no App: it read the second repository's installation, which answered 404 (`ErrNotInstalled`), printed `/settings/installations/<id>`, and once the repository was added there under "Repository access" GitHub reported it in the same installation within seconds; the command wrote `app: default` and pinned the existing tier to `target: default`.
- `billet check` verified the App on each repository on its own, installation and permissions (`actions: read`, `administration: write`, `metadata: read`) exactly as requested, and proved the first repository private.
- A token minted with `repositories: [first]` read the first repository (200) and answered 404 for the second, which the same installation selects. A mint naming the first repository in upper case was granted, so the names compare without case.
- For a repository of the owner the installation does not select, `GET /repos/{o}/{r}/installation` answered 404 and a mint naming it answered 422, "There is at least one repository that does not exist or is not accessible to the parent installation".
- Both repositories were served through `app.NewScaleSetClients` from one config: each ensured its own scale set, proved its repository private, and opened and closed a message session, and both sets were deleted.

The same day, with the second repository made public and the run repeated, `ValidatePrivatePool` refused it by name ("is public, and anyone's pull request against it would run in a container sharing this host's kernel") while the first stayed proved private; the narrowed token then read the public repository too (200), because a public repository's metadata answers any token, so it is the 404 for a private one that shows the narrowing. The repository was made private again afterwards.

