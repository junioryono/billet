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

A token is minted with `repository_ids` naming the one repository the proof read and the permissions `contents: write` and `pull_requests: write`. GitHub's answer is checked before the token is used: it must name exactly that repository, a `selected` repository selection, those permissions (with `metadata: read`, which GitHub adds, measured 2026-11-30), an expiry within the hour and past its renewal point, exactly one token, no App JWT, and no field named twice. A token whose answer is anything else is revoked at once, every token found in it under one ten-second deadline on a context of its own, and refused as could-not-tell, since the owner's access was just proved; the refusal says how many revocations GitHub confirmed, says so when a 201 yielded no token that could be revoked, and quotes nothing of the answer. A revocation is authenticated by the token itself, so a token whose target or key has gone can still be ended. Tokens last an hour. The workspace controller ([#1001](https://github.com/billet-dev/billet/issues/1001)) mints a workspace's token, proving its owner, just before each launch, fork and resume, once the golden and any fork's view are ready, and the start carries it to the node as a delivery (node wire 79, which hands it to the guest's root receiver; below it the owner is proved without a token, [#1191](https://github.com/billet-dev/billet/issues/1191)). It mints the next one, proving the owner again, twenty minutes before the last expires, and delivers it to the running guest with a `workspace_deliver` command; a renewal is a mint, so there is no way to renew without the proof. A token replaced by a renewal is not revoked, since it has at most twenty minutes left and its owner was just proved. Every token a workspace's VMM was given is revoked as soon as that VMM is no longer its running workspace's current one (when a suspend or a destroy begins, when the VMM is being stopped, or when another took its place), when it ends, and when GitHub refuses its owner. A start whose owner was recorded by GitHub's ids waits while no workspaces App is configured to ask, as it does while GitHub does not answer.

What a refusal does depends on what GitHub said:

- GitHub says the owner may not write (`no_write_access`), the installation does not reach the repository (`not_covered`), or the repository has left the target (`outside_target`): every token the workspace holds is revoked, the workspace runs on without one, and its owner is proved again every twenty minutes. A start in that state goes ahead without a token. A workspace whose owner was never recorded by GitHub's ids (from before migration 88) is never minted one.
- GitHub minted a token whose answer states a grant other than the one repository and two permissions: the token is revoked, the one in the guest kept, and the mint is asked again only after twenty minutes, or a quarter of what the guest's token has left if that is sooner, logged at error, since this is the installation's repository selection and asking again at once changes nothing.
- GitHub could not answer, or answered without saying what it granted: the token in the guest is kept and the mint asked again after thirty seconds, the wait doubling with each failure in a row up to twenty minutes but never past a quarter of what the guest's token has left, and never past five minutes while the controller knows of no token in the guest; a start waits for its token. A delivery the node could not confirm waits the same way, and is delivered again, not minted again, while its token is before its renewal point.

A token GitHub did not confirm revoked is asked again, eight a pass and the wait doubling, until five minutes past its expiry, since GitHub's clock may be that far behind billet's. A controller that stops revokes every token it minted and never proved delivered, each judged on its own, and asks again every revocation it still owes, four at a time within fifteen seconds, logging how many it could not confirm. A renewal is delivered only after the ledger, under the controller's claim, confirms its workspace's VMM still runs, and confirms it again once the node has answered: a token minted or answered after a successor took the claim, or after the VMM began to stop, is revoked, and one whose read could not be made is kept and delivered again. A mint is bounded at ninety seconds, a delivery at a minute, the mints one pass's starts wait on at two minutes, and the renewals one pass starts at two minutes, the rest taken first on the next pass; renewals run before anything else a pass asks of a node, so neither a stalled GitHub nor a stalled node holds up a running guest's token.

`billet ws show`, the API's workspace record (`token_refusal`) and `billet workspaces show` say why a running workspace has no token, in those words, so a person whose push fails can see it.

The tokens live in the controller's memory and nowhere else, since the ledger keeps nobody's GitHub token. A controller that starts, after a restart or a failover, mints every running workspace a fresh one on its first pass; the token the previous process delivered lives out its hour unrevoked, which is the one window this leaves.

## In the guest

The token reaches the guest only through its secrets' receiver (`billet guest secrets serve`, root, on vsock port 1008, answering the host alone), never its metadata, argv or a disk ([#1191](https://github.com/billet-dev/billet/issues/1191), [ADR-043](../reference/decisions/adr-043-workspace-secrets.md)). The receiver holds it in its ramfs at `/run/billet/secrets/token/repository-token`, the workspace account's file at 0400 in a directory other accounts may pass through but not list, replaced whole and the old one overwritten before it goes. So another account in the guest, and anything that can reach the metadata address from the guest's network, cannot read it, as every one of them could read the metadata; the workspace account itself has passwordless sudo, so this keeps the token from the guest's other accounts and never from its owner. A Firecracker node pushes it only once it has recorded the restored fork proved unique and released, and before it tells the guest its checkout, so it is in place before anything of the workspace runs; the metadata installed at the restore, before the proof, names the delivery by its kind alone (`deliveries`). A running guest's token is replaced by the same push, and the node gives one only to the fork it recorded, when it started it, as that workspace's and that repository's, and recorded proved unique and released. The guest's agent receives the `repository-token` kind only on a fork its hold marked unique, and sets the system git configuration of every workspace so that git asks billet for github.com:

```bash
git config --system credential.https://github.com.helper '!/usr/libexec/billet/billet guest repository-token'
git config --system credential.https://github.com.useHttpPath true
GH_TOKEN="$(billet guest repository-token --format token)" gh pr create ...   # read it again for each command
```

A golden built from a guest image older than this refuses any delivery, so its workspaces never mount their checkout: rebuild goldens from a current image. A golden whose guest still reads its token from its metadata (its barrier's revision below 6) is given none, since no token reaches the metadata any more: a start with a token on it is refused before its checkout is marked, naming the golden to build again, and a running one is handed its secrets and no token for as long as it runs, which the control plane logs (its owner is not refused, so no token refusal is shown), since a workspace keeps the golden it was created from: create it again from a golden built again for one that holds a token. Where the agent could not set the two keys it says so, and they can be set by hand as above.

It answers git only for `https://github.com` with no port, and only for the token's own repository, which git names only with `useHttpPath`: without it git asks for every github.com repository alike, so the helper answers nothing and says to set it. Anything else, a request described by a whole `url=` and input that is not git's, gets no answer either, so git asks its next helper. It never hands git an expired token, and `store` and `erase` do nothing. A token read into the environment is a copy that stops working within the hour, so read it again for each command rather than exporting it once.

## What is not here yet

- The key is kept only in a file under the file identity backend: `workspaces_app` is refused under `server.identity.backend: aws-ssm` and under `server.token_broker`, `billet local backup` does not archive it (it says so), and the host role does not install it ([#991](https://github.com/billet-dev/billet/issues/991)). A restored host therefore has no workspaces key until a new one is generated on the App's settings page and written to the configured path.
- The token's delivery has not been measured on a real Firecracker host: the receiver holding it after a launch, `UpdateRepositoryToken` replacing it, and the agent receiving it and mounting the checkout need a golden built from a guest image that carries the new agent. The receiver's store, the helper and git together are tested on Linux: a real clone and push through the helper against a server that demands the token, the token replaced between them, and nothing under `.git` holding it. The renewal through the workspaces App was measured live on 2026-12-01, the renewed token writing past the first token's hour and the first refused once it was out ("A workspace token's renewal" in the [workspaces App record](../reference/records/workspaces-app.md)).
