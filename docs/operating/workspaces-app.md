# The workspaces App and repository tokens

A workspace pushes its branch and opens its pull request through GitHub like any other client, and it needs `contents: write` and `pull_requests: write` to do it. The App billet registers runners with holds exactly what registering runners needs and refuses anything else in both directions, so workspaces use a second App of their own, one per target, created by the same manifest flow and verified the same way ([ADR-017](../reference/decisions/adr-017-workspaces.md), "GitHub and model credentials"). What it rests on was measured in [The workspaces App](../reference/records/workspaces-app.md).

**The App alone entitles no one.** An installation covering a repository says nothing about who may use it. Before a workspace is created or forked, and before any token is minted or renewed, billet asks GitHub whether the workspace's owner may write to that repository, and refuses on anything but yes, including an answer it could not get.

## Creating it

The target must already be in the config, with its runner App:

```bash
billet github-app create --workspaces --config /etc/billet/billet.yaml            # the github block's target
billet github-app create --workspaces --config /etc/billet/billet.yaml --target beta
```

It discloses the three permissions (`metadata: read`, `contents: write`, `pull_requests: write`), opens GitHub's form for the target's owner, saves the private key the moment GitHub issues it (beside the config as `app-private-key-workspaces.pem`, or `app-private-key-workspaces-<target>.pem`, mode 0600), waits for the installation, and records the App under the target:

```yaml
github:
  org: acme
  app_id: 12345
  installation_id: 67890
  private_key_path: /etc/billet/app-private-key.pem
  workspaces_app:
    app_id: 777
    client_id: Iv23liExample
    installation_id: 888
    private_key_path: /etc/billet/app-private-key-workspaces.pem
```

**Install it on the repositories workspaces may be made for, and no others.** The installation's repository selection is the target's policy: a repository it does not reach is refused. For a repository target, the App serves that one repository whatever its installation reaches.

Everything the command can refuse, it refuses before GitHub is asked anything, because GitHub issues an App's private key once: a target the config does not declare, a target that already has one, `--org`, `--repository` or an `--actions-*` flag beside `--workspaces`, a key path another App already uses, and a config the block cannot be written into and loaded back from.

## What `billet check` says

`billet check` proves each target's workspaces App the way it proves the runner App: the key signs a JWT GitHub accepts, the App is installed on the target's owner and not suspended, the installation is the configured one, and its permissions are exactly the three, in both directions. A mismatch fails the check, because an App holding more than a workspace needs falsifies the credential-isolation claim whether or not a workspace ever runs. GitHub not answering is reported as UNVERIFIED and decides nothing. A key file that is missing is said, and does not fail the check: nothing reads the key until a workspace is created, so its absence refuses workspaces and stops no runner.

## What billet proves before every token

A workspace is recorded with its owner and its organisation by GitHub's numeric ids, resolved once when it is created, because a login can be renamed and then taken by someone else. Every proof after that asks by id, through the workspaces App's installation, with a token that holds only `metadata: read` and never leaves the control plane:

1. the repository is inside the target (its owner, or for a repository target that repository alone), checked before GitHub is asked;
2. `GET /repos/{owner}/{repo}` answers that repository by that name (a renamed repository's redirect is never followed), owned by the workspace's organisation, and not archived;
3. `GET /user/{id}` gives the owner's login now;
4. `GET /repos/{owner}/{repo}/collaborators/{login}/permission` answers that same user id with `admin` or `write`.

Read, none, a login GitHub does not know, a 404 and an answer that contradicts itself all refuse. GitHub unavailable is could-not-tell, which refuses too.

## What a token reaches

A token is minted with `repository_ids` naming the one repository the proof read and the permissions `contents: write` and `pull_requests: write`. GitHub's answer is checked before the token is used: it must name exactly that repository, those permissions (with `metadata: read`, which GitHub may add), and an expiry within the hour. A token whose answer reaches more is revoked at once and refused. Tokens last an hour. The loop that runs a workspace ([#976](https://github.com/billet-dev/billet/issues/976)) mints the next one twenty minutes before the last expires, which proves the owner again, and revokes a token when its workspace is destroyed or a renewal no longer proves its owner; a renewal is a mint, so there is no way to renew without the proof.

## In the guest

The token reaches the guest only through its metadata (`latest/meta-data/billet/repository-token`), never argv or a file, and a running guest's token is replaced there by a merge that leaves every other key as it was. `billet guest repository-token` is git's credential helper for it, read fresh on every call:

```bash
git config --global credential.https://github.com.helper '!billet guest repository-token'
export GH_TOKEN="$(billet guest repository-token --format token)"   # for tools that read a token
```

It answers git only for `https://github.com`, and when git sends a path (`credential.useHttpPath`), only for the token's repository; anything else gets no answer, so git asks its next helper. It never hands git an expired token, and `store` and `erase` do nothing.

## What is not here yet

- The key is kept only in a file under the file identity backend: `workspaces_app` is refused under `server.identity.backend: aws-ssm` and under `server.token_broker`, `billet local backup` does not archive it (it says so), and the host role does not install it ([#991](https://github.com/billet-dev/billet/issues/991)). A restored host therefore has no workspaces key until a new one is generated on the App's settings page and written to the configured path.
- A Firecracker host launching a workspace with its first token, and the renewal loop, are [#976](https://github.com/billet-dev/billet/issues/976)'s.
