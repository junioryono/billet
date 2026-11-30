# The workspaces App and repository tokens

A workspace pushes its branch and opens its pull request through GitHub like any other client, and it needs `contents: write` and `pull_requests: write` to do it. The App billet registers runners with holds exactly what registering runners needs and refuses anything else in both directions, so workspaces use a second App of their own, one per target, created by the same manifest flow and verified the same way ([ADR-017](../reference/decisions/adr-017-workspaces.md), "GitHub and model credentials"). What it rests on was measured in [The workspaces App](../reference/records/workspaces-app.md).

**The App alone entitles no one.** An installation covering a repository says nothing about who may use it. Before a workspace is created or forked, and before any token is minted or renewed, billet asks GitHub whether the workspace's owner may write to that repository, and refuses on anything but yes, including an answer it could not get.

## Creating it

The target must already be in the config, with its runner App:

```bash
billet github-app create --workspaces --config /etc/billet/billet.yaml            # the github block's target
billet github-app create --workspaces --config /etc/billet/billet.yaml --target beta
```

It discloses the three permissions (`metadata: read`, `contents: write`, `pull_requests: write`), opens GitHub's form for the target's owner, saves the private key the moment GitHub issues it (beside the config as `workspaces-app-private-key.pem`, or `workspaces-app-private-key-<target>.pem`, mode 0600, recorded by its absolute path), waits for the installation, and records the App under the target. It writes the block only into the file as it read it before the browser opened: a config changed meanwhile is left alone, and the block is printed for you to add, since the App exists by then.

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
    private_key_path: /etc/billet/workspaces-app-private-key.pem
```

**Install it on the repositories workspaces may be made for, and no others.** The installation's repository selection is the target's policy: a repository it does not reach is refused. For a repository target, the App serves that one repository whatever its installation reaches.

Everything the command can refuse, it refuses before GitHub is asked anything, because GitHub issues an App's private key once: a target the config does not declare, a target that already has one, `--org`, `--repository` or an `--actions-*` flag beside `--workspaces`, a key path another App already uses, and a config the block cannot be written into and loaded back from. Config also refuses a workspaces App that is any target's runner App. A repository two targets serve alike loads, but every create, golden build and mint for it is refused, since which App proves it must not depend on the order the file was written in.

## What `billet check` says

`billet check` proves each target's workspaces App the way it proves the runner App: the key signs a JWT GitHub accepts, the App is installed on the target's owner and not suspended, the installation is the configured one, and its permissions are exactly the three, in both directions. A mismatch fails the check, because an App holding more than a workspace needs falsifies the credential-isolation claim whether or not a workspace ever runs. GitHub not answering is reported as UNVERIFIED and decides nothing. A key file that is missing is said, and does not fail the check: nothing reads the key until a workspace is created, so its absence refuses workspaces and stops no runner.

## What billet proves before every token

A repository is named by its owner/name once, when a golden is built for it or a workspace is created, and by GitHub's numeric id from then on; so are the workspace's owner and organisation. A repository can be renamed and its old name given to another, and a login renamed and taken by someone else, and a proof that followed either would be about someone else. The ids are recorded on the workspace and on the golden, and a workspace starts only from a golden of the same repository id. Every proof asks through the workspaces App's installation, with a token that holds only `metadata: read` and never leaves the control plane:

1. the repository is inside the target (its owner, or for a repository target that repository alone), checked before GitHub is asked;
2. `GET /repositories/{id}` answers that repository, still by the name the workspace was made for (a renamed or transferred repository is could-not-tell until the workspace is made again for the name it has), owned by the workspace's organisation, and not archived;
3. `GET /user/{id}` gives the owner's login now;
4. `GET /repositories/{id}/collaborators/{login}/permission` answers that same user id with `admin` or `write`.

Read or none (with a push flag that agrees), a user id GitHub does not know, a repository the installation does not reach and an archived repository are verdicts, and refuse. GitHub unavailable, a throttle, a redirect, an answer missing what the proof reads, an answer that names a field twice, a role and a push flag that disagree in either direction, and a login GitHub knew a moment ago but not on the permission read are could-not-tell, which refuses too, and which the loop never reads as the owner losing access.

## What a token reaches

A token is minted with `repository_ids` naming the one repository the proof read and the permissions `contents: write` and `pull_requests: write`. GitHub's answer is checked before the token is used: it must name exactly that repository, a `selected` repository selection, those permissions (with `metadata: read`, which GitHub adds, measured 2026-11-30), an expiry within the hour and past its renewal point, exactly one token, no App JWT, and no field named twice. A token whose answer is anything else is revoked at once, every token found in it under one ten-second deadline on a context of its own, and refused as could-not-tell, since the owner's access was just proved; the refusal says how many revocations GitHub confirmed, says so when a 201 yielded no token that could be revoked, and quotes nothing of the answer. A revocation is authenticated by the token itself, so a token whose target or key has gone can still be ended. Tokens last an hour. The loop that runs a workspace ([#976](https://github.com/billet-dev/billet/issues/976)) mints the next one twenty minutes before the last expires, which proves the owner again, and revokes a token when its workspace is destroyed or a renewal no longer proves its owner; a renewal is a mint, so there is no way to renew without the proof.

## In the guest

The token reaches the guest only through its metadata (`latest/meta-data/billet/repository-token`), never argv or a file, and a running guest's token is replaced there by a merge that leaves every other key as it was. `billet guest repository-token` is git's credential helper for it, read fresh on every call:

```bash
git config --global credential.https://github.com.helper '!billet guest repository-token'
git config --global credential.https://github.com.useHttpPath true
GH_TOKEN="$(billet guest repository-token --format token)" gh pr create ...   # read it again for each command
```

It answers git only for `https://github.com` with no port, and only for the token's own repository, which git names only with `useHttpPath`: without it git asks for every github.com repository alike, so the helper answers nothing and says to set it. Anything else, a request described by a whole `url=` and input that is not git's, gets no answer either, so git asks its next helper. It never hands git an expired token, and `store` and `erase` do nothing. A token read into the environment is a copy that stops working within the hour, so read it again for each command rather than exporting it once.

## What is not here yet

- The key is kept only in a file under the file identity backend: `workspaces_app` is refused under `server.identity.backend: aws-ssm` and under `server.token_broker`, `billet local backup` does not archive it (it says so), and the host role does not install it ([#991](https://github.com/billet-dev/billet/issues/991)). A restored host therefore has no workspaces key until a new one is generated on the App's settings page and written to the configured path.
- A Firecracker host launching a workspace with its first token, and the renewal loop, are [#976](https://github.com/billet-dev/billet/issues/976)'s.
