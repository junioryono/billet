# Workspace secrets

A workspace's application needs secrets billet did not mint: an `.env`, API keys a tool reads from the environment, a credentials file. billet keeps them in the ledger, each value sealed under a key the ledger never holds, and delivers them to a workspace one way ([ADR-039](../reference/decisions/adr-039-workspace-secrets.md)).

**What exists today is the store and the custody of its keys.** Declaring secrets through the API and the CLI, syncing them from 1Password, and delivering them into a running workspace come in the stages ADR-039 lists, and workspaces themselves are refused until Firecracker runs them ([Workspaces](workspaces.md)). This page is the operator's half that already holds: the keys, where they live, and how they travel.

## What a secret is, and who may write one

A secret is an environment variable or a file at a path, declared at a scope: one person's (in one organisation, on the repositories they list), a repository's, or an organisation's. A workspace receives the union for its owner and its repository, and when two scopes declare the same name the narrower wins: a person's over the repository's, the repository's over the organisation's.

Whoever writes a secret can run code in every workspace that receives it: a value in a variable or a file a tool reads is code for that tool. So billet decides who may declare at a scope, from what it proves:
- a repository's secrets, its admin, proved through the [workspaces App](workspaces-app.md) (only GitHub's `admin` proves; `maintain` and `write` do not);
- a person's own, that person;
- an organisation's, nobody yet: nothing the workspaces App holds proves an organisation's admin ([the record](../reference/records/workspace-secrets.md)), so those are refused;
- an operator on the controller host, at a person's or a repository's scope, recorded as `operator <name>` and not proved by GitHub. The operator already holds the keys and the ledger.

billet refuses whatever is never legitimate, whoever asks: environment names a loader, a shell, git or an interpreter reads on start (`LD_*`, `PATH`, `NODE_OPTIONS` and the rest), names billet sets itself, and any file outside the checkout and `~/.billet/secrets/`, or inside a `.git` directory. A file a tool executes on entry (`.envrc`, a `Makefile`, `.npmrc`, `~/.aws/config`, `~/.ssh/config`) is accepted only when its declaration names that exact path and is confirmed.

Revoking a secret stops its future deliveries. It cannot erase a value a running workspace already read, and the workspace's egress policy ([Egress](egress.md)) is the only control on what an agent holding it sends out.

## The keys

Each value is sealed under its scope's data key, and each data key is wrapped under a key-encryption key: a file under the control plane's identity directory, `secret-keys/<id>.key`, mode 0600 in a 0700 directory. The ledger holds the sealed values, the wrapped data keys and the id of every key-encryption key it was ever given, and never a key. A copy of the ledger on its own (an archive, a replica, a database dump) opens nothing.

```bash
billet workspaces secrets key init --by alice      # make the first key; nothing if one is current
billet workspaces secrets key status               # every key the ledger names, and whether this host holds it
billet workspaces secrets key rotate --by alice    # a new current key; every data key re-wrapped, no value touched
billet workspaces secrets key retire <key> --by alice
billet workspaces secrets key export --to /somewhere/else
billet workspaces secrets key import --from /somewhere/else/secret-keys-<digest>
```

- **A key the ledger names and this host does not hold is never replaced.** The control plane runs on, and every value sealed under that key waits until the key is imported. `billet check` and `key status` name it.
- **A retirement is permitted only by the ledger's proof** that no data key is wrapped under the key any more, which a rotation makes true. The file is moved to `secret-keys/retired/`, never deleted: `billet local recover` can bring back a ledger that still names it.
- **The keys are kept in files only under the file identity backend.** A deployment whose identity lives in Parameter Store (`server.identity.backend: aws-ssm`) is refused, as a [workspaces App](workspaces-app.md)'s key is, until #991.

- **A key file is held to the ledger's record of it.** The ledger keeps a fingerprint of each key (one that commits to the key without revealing it), and the file carries the same one. A file that is damaged, or holds another key under the id, is reported `WRONG KEY` and is never used, archived or imported; one billet cannot read (a link, a mode its group can read) is `UNREADABLE`, never `ABSENT`.
- **A rotation is no remedy for a leaked key.** It re-wraps the data keys and does not replace them, so whoever holds an old key and a copy of the ledger from before the rotation still opens every value in that copy.
- **What the keys protect is copies of the ledger.** A writer of the live ledger is already trusted with who receives what (which owner a workspace has, which repositories a list names), and the keys do not stand between such a writer and a value.

`key init`, `rotate`, `retire` and `import` take the identity directory's exclusion, as `billet ca rotate` does, and run as root give each file they wrote to the service account, named and never walked. `key status` and `key export` only read: they take no lock and create nothing in the identity directory. `key init` and `key rotate` make a key on the host they run on, which may be a standby, and each says that until the key is exported and imported on every other controller, this host holds its only copy.

## Backups: the ledger and its keys never travel together

`billet local backup` writes the ledger's archive as it always has, with no key in it, and an archive of the keys to a directory of its own:

```bash
billet local backup --out /var/lib/billet/backups/<time> --secret-keys-to /var/lib/billet/secret-key-backups
```

The packaged `billet-backup.service` passes both. A key archive is named for the set of keys it holds, so a nightly backup writes a new one only after a key is made or rotated; one already under that name is verified, never trusted by its name. A retired key that no file holds any more wraps nothing, so the backup notes it and archives the rest. A backup of a ledger that names a key and is given no `--secret-keys-to` writes the ledger's archive and then fails, naming the flag, so a timer whose unit was edited away from it is noticed.

**Keep the two apart.** An archive of the ledger and an archive of its keys together open every value; either alone opens none. So once the ledger names a key, the directory key archives go into (`--secret-keys-to`, `key export --to`) and the directory a ledger's archive goes into (the one `--out` is in, and the packaged `/var/lib/billet/backups`) must be apart: neither inside the other, neither inside the identity directory, and neither inside an archive of the other kind. Both are checked before either archive is written, so `--out /srv/b/ledger --secret-keys-to /srv/b/keys` is refused whole. A key collection that already holds a deployment archive, or a ledger collection that already holds a key archive, is refused too; anything there billet cannot read is passed over rather than stopping a backup. Paths are judged as the filesystem resolves them, and a link that leads nowhere is refused. Archives you place by hand elsewhere are yours to keep apart. Run `key export` as the service account: an archive root wrote is root's, and a backup run as the service account into the same directory cannot read it.

## Restoring, recovering, a standby and a retirement

- **A restore** takes the key archive beside the deployment's: `billet local restore --from <archive> --old-controller-fenced --secret-keys <key archive>`. The key archive is checked against the deployment before anything is installed, and imported once the restore is complete, each key held to the fingerprint the restored ledger recorded. After every restore, with `--secret-keys` or without, it names any key the restored ledger needs that the host does not hold (a key archive older than a later rotation leaves the rotated key out); that, or a failed import, is a warning over a complete restore, never a failed restore. The restore reads the restored ledger's keys without opening it as anything that would change it, so a ledger of an older schema is compared only after the control plane has started and migrated it. Restored without the keys, the deployment runs and opens no workspace secret until `billet workspaces secrets key import` puts them back.
- **A recovery** (`billet local recover`) puts the ledger back over itself and leaves the keys where they are.
- **A standby** of an active/passive pair shares the ledger and keeps an identity directory of its own. Before it can open values after a promotion it needs the keys: `key export` on the active controller, `key import` on the standby, after every rotation as well. `billet check` on the standby names any key it lacks.
- **A controller's retirement** archives its identity directory whole, keys included, into the host's root-only `retired/`; the survivor keeps its own copy.
