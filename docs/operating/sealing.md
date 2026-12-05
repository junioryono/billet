# Sealing

Some things billet keeps at rest belong to someone else: a workspace's secrets, an application's saved browser state. billet seals each of them under a key the ledger never holds, so a copy of the ledger (an archive, a replica, a database dump) opens none of them on its own ([ADR-039](../reference/decisions/adr-039-sealing.md)). This page is the operator's half: the keys, where they live, and how they travel.

**Three things seal through it, and nothing else does:** a workspace's secrets ([ADR-043](../reference/decisions/adr-043-workspace-secrets.md)), an application's saved browser contexts ([Applications](applications.md#browser-contexts)), and a suspended workspace's memory and state, which its node seals ([Workspaces](workspaces.md#only-an-explicit-request-stops-one)). Each is a domain of its own (`workspace-secrets`, `browser-contexts`, `workspace-generations`), and a key-encryption key is a file under the identity directory or a key in AWS KMS.

## The encryption

Every value is encrypted with **AES-256-GCM**, in two levels:

- **A value** is sealed under its owner's data key: AES-256-GCM with a 256-bit key, a fresh random 96-bit nonce for every seal (carried in front of the ciphertext) and a 128-bit tag, written as base64. Its associated data names where it belongs: `billet-sealed-value/1`, the deployment, the domain, the owner, the data key's id, and the fields the feature binds (a row's id, its name, its version), each written as its length (an unsigned varint) and then its bytes, so no two lists encode alike.
- **A data key** is 256 bits from the operating system's random source. Under a key file it is wrapped the same way, AES-256-GCM with a 96-bit random nonce and a 128-bit tag under the 256-bit key-encryption key, its associated data `billet-sealed-dek/1`, the deployment, the domain, the owner, the data key's id and the key-encryption key's id. Under a key in AWS KMS, KMS makes it (`GenerateDataKey`, `KeySpec` `AES_256`) or wraps it (`Encrypt`), bound to the same names as its encryption context, and only KMS opens it again (`Decrypt`); how KMS encrypts under its own key is AWS's ([the KMS cryptographic details](https://docs.aws.amazon.com/kms/latest/cryptographic-details/intro.html)).
- **A large value** (a browser context's profile, up to 256 MiB) is sealed as a stream of segments: a header of `billet-sealed-stream/1`, a 32-byte random salt and a 7-byte random nonce prefix; a 256-bit subkey derived for that stream alone with HKDF-SHA256 from the data key, the salt and the value's associated data; and segments of at most 64 KiB, each AES-256-GCM under the subkey with a 128-bit tag, its 96-bit nonce the prefix, the segment's index (4 bytes, big-endian) and a byte that says whether it is the last, and its associated data the header. A segment moved, dropped or repeated, and a stream cut short or extended, fails to open.
- **A key file** holds a 256-bit key-encryption key and a fingerprint of it, HMAC-SHA256 under the key itself of `billet-sealing-key-fingerprint/1`, the deployment and the key's id, which the ledger records too, so a file holding another key under the id is never used.

[ADR-039](../reference/decisions/adr-039-sealing.md) says why each binding is there.

## The keys

Each value is sealed under its owner's data key, and each data key is wrapped under a key-encryption key: a file under the control plane's identity directory, `sealing-keys/<id>.key`, mode 0600 in a 0700 directory. The ledger holds the sealed values, the wrapped data keys and the id of every key-encryption key it was ever given, and never a key. A copy of the ledger on its own (an archive, a replica, a database dump) opens nothing.

```bash
billet sealing key init --by alice      # make the first key; nothing if one is current
billet sealing key status               # every key the ledger names, and whether this host holds it
billet sealing key rotate --by alice    # a new current key; every data key re-wrapped, nothing sealed touched
billet sealing key retire <key> --by alice
billet sealing key export --to /somewhere/else
billet sealing key import --from /somewhere/else/sealing-keys-<digest>
```

- **A key the ledger names and this host does not hold is never replaced.** The control plane runs on, and everything sealed under that key waits until the key is imported. `billet check` and `key status` name it.
- **A retirement is permitted only by the ledger's proof** that no data key is wrapped under the key any more, which a rotation makes true. The file is moved to `sealing-keys/retired/`, never deleted: `billet local recover` can bring back a ledger that still names it.
- **The keys are kept in files only under the file identity backend.** A deployment whose identity lives in Parameter Store (`server.identity.backend: aws-ssm`) is refused, as a [workspaces App](workspaces-app.md)'s key is: hold its key in AWS KMS instead ([below](#keys-held-in-aws-kms)).

- **A key file is held to the ledger's record of it.** The ledger keeps a fingerprint of each key (one that commits to the key without revealing it), and the file carries the same one. A file that is damaged, or holds another key under the id, is reported `WRONG KEY` and is never used, archived or imported; one billet cannot read (a link, a mode its group can read) is `UNREADABLE`, never `ABSENT`.
- **A rotation is no remedy for a leaked key.** It re-wraps the data keys and does not replace them, so whoever holds an old key and a copy of the ledger from before the rotation still opens everything sealed in that copy.
- **A shred destroys an owner's data key** (the features that seal decide when: deleting a browser context, removing a secret's scope): billet opens nothing sealed under it again, and no backup whose copy of the ledger is taken afterwards holds it (one already running when the shred commits may). A copy of the ledger taken before the shred still holds the wrapped data key, and so can the database's own files until it reuses the space (a raw copy of the live SQLite file, PostgreSQL's write-ahead log or a replica), so keep the ledger's archives no longer than you need them, and treat a copy of the database's own files as you would one taken before the shred. Each holds only the data key sealed under the key-encryption key, never the key itself, so none opens anything without that key. To make a shred reach them too: `billet sealing key rotate`, then `billet sealing key retire <old key>`, then delete `sealing-keys/retired/<old key>.key` on every controller and every key archive that holds it (its manifest names its keys). The cost: every backup of the ledger taken before the rotation then opens nothing at all, values never shredded included, so keep the backups taken after it.
- **What the keys protect is copies of the ledger.** A writer of the live ledger is already trusted with who receives what (which owner a workspace has, which repositories a list names), and the keys do not stand between such a writer and what is sealed.

`key init`, `rotate`, `retire` and `import` take the identity directory's exclusion, as `billet ca rotate` does, and run as root give each file they wrote to the service account, named and never walked. `key status` and `key export` only read: they take no lock and create nothing in the identity directory. `key init` and `key rotate` make a key on the host they run on, which may be a standby, and each says that until the key is exported and imported on every other controller, this host holds its only copy.

## Keys held in AWS KMS

A key can be held in AWS KMS instead of a file. billet then never holds its bytes, so nothing about the key travels with a backup, and every controller uses it with its own AWS credentials:

```bash
billet sealing key init --kms arn:aws:kms:<region>:<account>:key/<id> --by alice   # the first key, in KMS
billet sealing key rotate --kms arn:aws:kms:<region>:<account>:key/<id> --by alice # rotate to a key in KMS
billet sealing key rotate --by alice                                                # rotate back to a key file
```

- **Give the control plane's AWS credentials exactly three actions on exactly that key**, and nothing else: billet never describes, disables or deletes a key, so its credentials never need to. `billet init iam --control-plane-sealing --config /etc/billet/billet.yaml` prints the grant for every key in KMS the ledger names that values still wait on, read from the ledger itself (a key retired once it wraps nothing is left out); the Terraform module's `sealing_kms_key_arns` renders the same statement on the controller's role. It is the statement billet's own IAM generator renders (`awspolicy.Sealing`), and the one the live run's role carried:

  ```json
  {"Sid": "BilletSealingKeys", "Effect": "Allow",
   "Action": ["kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey"],
   "Resource": ["arn:aws:kms:<region>:<account>:key/<id>"]}
  ```

  The key must be symmetric (`SYMMETRIC_DEFAULT`, `ENCRYPT_DECRYPT`), and is named by its full ARN, never an alias: a partition, a region, a 12-digit account and a key id, with no policy variable. The partition must be `aws`, `aws-cn` or `aws-us-gov`, matching the region; billet derives no endpoint in the ISO partitions or the European Sovereign Cloud. billet refuses a redirect from KMS rather than follow it, and never quotes what KMS answered beyond an error code it is known to send.
- **A key is named only once it answers.** `key init --kms` and `key rotate --kms` ask KMS for a data key and open it again before the ledger names the key; `key status` and `billet check` ask the same way, and say which of three things KMS answered: the key opened what it made, KMS refused the key (disabled, pending deletion, or it opened another data key), or it could not be asked (denied, throttled, unreachable), which is never read as a refusal. `key import` does not ask, and says so.
- **Every open asks KMS,** so the moment KMS refuses the key (you disable it, or schedule its deletion), nothing sealed under it opens anywhere. That is also a KMS call for every open.
- **The binding is not secret.** KMS logs each data key's encryption context in CloudTrail in the clear, and billet puts only names and ids there (the deployment, the domain, the owner, the data key's and the key's ids), never a value.
- **Retiring a key in KMS** is the ledger's proof that it wraps nothing; the key itself is yours to disable, or to schedule for deletion, in AWS. A key pending deletion is refused at once, and destroyed when its waiting period ends; until then its deletion can still be cancelled. Because a retirement is what tells you that, the same KMS key named again under another id (a rotation out of KMS and back) keeps both from retiring while either is current or wraps a data key, and a KMS key once retired is never named again. A retirement speaks for this ledger and that one ARN: a multi-Region key's replicas (`mrk-` keys) share its key material and each opens what another wrapped, so before destroying one to make a shred reach older copies, account for every replica and every other user of the key.
- **Under the store identity backend** (`server.identity.backend: aws-ssm`), where key files are refused, a key in KMS is the answer. `key status` and `billet check` report any key file the ledger still names as refused there, without reading it, and still ask KMS about the rest; retiring a key file, rotating away from a current one, or `key init --kms` past one is refused there before anything changes. `key status` fails when a key values wait on (the current key, or one that still wraps a data key, whatever its state) is proved unusable, says separately when a key file could not be read or KMS could not be asked, and fails when a data key names a key the ledger does not register at all.

What was measured against a real key is in [the record](../reference/records/sealing-kms.md).

## Backups: the ledger and its keys never travel together

`billet local backup` writes the ledger's archive as it always has, with no key in it, and an archive of the keys to a directory of its own:

```bash
billet local backup --out /var/lib/billet/backups/<time> --sealing-keys-to /var/lib/billet/sealing-key-backups
```

The packaged `billet-backup.service` passes both. A key archive is named for the set of keys it holds, so a nightly backup writes a new one only after a key is made or rotated; one already under that name is verified, never trusted by its name. A retired key that no file holds any more is noted and the rest archived, unless the ledger still wraps a data key under it, which a ledger writer can do: then the backup fails, naming it. A deployment whose key files are all retired and wrap nothing (one that moved into KMS and destroyed its old key file) needs no key archive, and its backup says so; one whose data keys name a key the ledger does not register at all is refused. A backup of a ledger that names a key and is given no `--sealing-keys-to` writes the ledger's archive and then fails, naming the flag, so a timer whose unit was edited away from it is noticed.

**Keep the two apart.** An archive of the ledger and an archive of its keys together open everything sealed; either alone opens none. So once the ledger names a key, the directory key archives go into (`--sealing-keys-to`, `key export --to`) and the directory a ledger's archive goes into (the one `--out` is in, and the packaged `/var/lib/billet/backups`) must be apart: neither inside the other, neither inside the identity directory, and neither inside an archive of the other kind. Both are checked before either archive is written, so `--out /srv/b/ledger --sealing-keys-to /srv/b/keys` is refused whole. A key collection that already holds a deployment archive, or a ledger collection that already holds a key archive, is refused too; anything there billet cannot read is passed over rather than stopping a backup. Paths are judged as the filesystem resolves them, and a link that leads nowhere is refused. Archives you place by hand elsewhere are yours to keep apart. Run `key export` as the service account: an archive root wrote is root's, and a backup run as the service account into the same directory cannot read it.

## Restoring, recovering, a standby and a retirement

- **A restore** takes the key archive beside the deployment's: `billet local restore --from <archive> --old-controller-fenced --sealing-keys <key archive>`. The key archive is checked against the deployment before anything is installed, and imported once the restore is complete, each key held to the fingerprint the restored ledger recorded. After every restore, with `--sealing-keys` or without, it names any key the restored ledger needs that the host does not hold (a key archive older than a later rotation leaves the rotated key out); that, or a failed import, is a warning over a complete restore, never a failed restore. The restore reads the restored ledger's keys without opening it as anything that would change it, so a ledger of an older schema is compared only after the control plane has started and migrated it. Restored without the keys, the deployment runs and opens nothing sealed until `billet sealing key import` puts them back.
- **A recovery** (`billet local recover`) puts the ledger back over itself and leaves the keys where they are.
- **A standby** of an active/passive pair shares the ledger and keeps an identity directory of its own. Before it can open what is sealed after a promotion it needs the keys: `key export` on the active controller, `key import` on the standby, after every rotation as well. `billet check` on the standby names any key it lacks.
- **A controller's retirement** archives its identity directory whole, keys included, into the host's root-only `retired/`; the survivor keeps its own copy.
