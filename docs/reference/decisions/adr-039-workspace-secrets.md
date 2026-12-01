# ADR-039: Workspace secrets, sealed under keys the ledger never holds

Accepted, 2026-11-30. Issue #1008, part of #520. Being implemented in stages: the store, the custody of its keys and the measurement of what proves an admin are built (stage 1); declarations through the API and the CLI (stage 2), the 1Password source (stage 3) and delivery into a running workspace (stage 4, after #976) are not yet.

## Context

A workspace runs an application's whole stack ([ADR-017](adr-017-workspaces.md)), and a real stack needs secrets: an application's `.env`, API keys a tool reads from the environment, credentials a script reads from a file. billet gives a workspace two credentials of its own, the agent's sign-in in the owner's credential home (#513) and a repository token (#512), and nothing else. The ways that are left (pasting into a terminal, baking into an image or a golden) put secrets where ADR-017 says they must never be: in a snapshot another workspace restores, in a log, in an image anyone holding it can read.

A secret's writer can run code in every workspace that receives it, whatever billet polices: a value in an environment variable or a file a tool reads is code for that tool. So the question is not only where a value is kept, but who may say which names and paths a workspace receives at all.

## Decision

### One store, one delivery path, and the mapping is billet's

billet keeps workspace secrets in the ledger, sealed, and delivers them to a workspace one way. Which names and paths exist, at which scope and for which repositories, is declared in billet, by someone billet has proved may write that scope. A value comes either from billet itself (written through the CLI or the API) or from an outside reference the declaration names (`op://vault/item/field`). An outside source supplies values and never names, paths or scopes, so someone who can write to a vault cannot plant anything the scope's admin did not declare.

### Scopes, reach and precedence

A secret belongs to an owner, a repository or an organisation, each named by GitHub's numeric ids and never by a login or a name, for the reason migration 88 records:
- an owner's secret is one person's in one organisation, and reaches only their workspaces on the repositories its access list names;
- a repository's reaches every workspace on that repository, and names no others;
- an organisation's reaches its workspaces on every repository, or on those its list names.

A workspace receives the union for its owner and repository, a narrower scope winning by name: an owner's over a repository's, a repository's over an organisation's. GitHub's Codespaces secrets take the same order between a repository and an organisation ("the secret at the lowest level takes precedence", [docs.github.com](https://docs.github.com/en/codespaces/managing-codespaces-for-your-organization/managing-development-environment-secrets-for-your-repository-or-organization), read 2026-11-30); an owner's secret is narrower still, one person on the repositories they listed. A workspace that has ended, a golden build (which has no workspace), and a workspace whose owner was never recorded by GitHub's ids receive nothing.

### Who may declare

- **A repository's admin**, proved through the target's workspaces App by the collaborator-permission endpoint, read by the repository's id and the person's id: only `permission: admin` proves ([the workspace secrets record](../records/workspace-secrets.md)).
- **An owner**, for their own scope: the signed-in person whose GitHub id is the owner's, every repository on the list proved writable by them as a workspace's create proves it.
- **An organisation's admin: nobody yet.** Nothing the workspaces App holds proves one (measured 2026-11-30: the membership read is refused, the member check redirects, and the admin listing answers an empty list, which billet reads as could-not-tell and never as no). Organisation-scoped declarations are refused, naming that answer, until a proof exists. Adding `members: read` to the workspaces App's exact permission set was weighed and not taken.
- **An operator** on the controller host may declare at an owner's or a repository's scope through `billet workspaces secrets`, recorded in the audit as `operator <name>` and said plainly to be unproved by GitHub. An operator already holds the key-encryption keys and the ledger, so this adds no power; it is how a deployment that runs no edge loads its secrets.

### What is refused whoever declares

One set of rules, in `internal/workspacesecret`, which a declaration and a delivery both apply:
- **Environment names**: a name that is not a portable variable's; anything starting `LD_`, `DYLD_`, `GIT_`, `BASH_`, `PYTHON`, `PERL5`, `RUBY` or `NODE_`; `PATH`, `ENV`, `HOME`, `SHELL`, `PROMPT_COMMAND`, `IFS` and `CDPATH`; and any name billet sets (`BILLET_*`, `GH_TOKEN`, `GITHUB_TOKEN`). Compared without regard to case.
- **File paths**: an allowlist of two roots, the checkout (a relative path, `api/.env`) and one billet-provided directory in the home, `~/.billet/secrets/`. Within them, a `.git` component anywhere, `.` and `..`, an absolute path, a control character and a backslash are refused, and a file a tool executes or reads as configuration on entry or on build (`.envrc`, `Makefile`, `.npmrc`, a shell's startup file, a compose override, anything under `.husky/`, `.githooks/`, `.vscode/` or `.devcontainer/`) only when the declaration names that exact path and its scope's admin confirms it. Outside the two roots, a short list of exact paths tools read where they are (`~/.ssh/config`, `~/.aws/config`, `~/.aws/credentials`, `~/.kube/config`, `~/.npmrc`, `~/.netrc`, a shell's startup files and `~/.gitconfig`) is accepted on the same confirmation, which is how this record reads #1008's confirm-required list. Whether a path crosses a symlink is the guest's to refuse, because only the guest sees its filesystem.
- **Bounds**: an environment value is at most 32 KiB with no NUL byte, a file at most 1 MiB, and everything one workspace receives at most 4 MiB, a union past it refused whole before any ciphertext is read. None is a metadata service's cap, because no value travels through one.

A workspace's union is read in one statement that also reads the workspace's eligibility and its scopes from its own row, so no termination committed in between makes a result that held at no instant; only the winners' ciphertexts are then read, held to the versions chosen, and a change in between is answered as one to ask again. A value billet cannot open (its data key gone) is refused for its name, never replaced by a wider scope's value of the same name.

### Two levels of key, and the ledger holds neither

Each value is sealed (AES-256-GCM, a fresh random nonce each time) under its scope's data key, and each data key is wrapped under a key-encryption key. The ledger holds the wrapped data keys and the sealed values; the key-encryption keys are files under the control plane's identity directory (`secret-keys/<id>.key`, 0600 in a 0700 directory, each naming its deployment), so a copy of the ledger (an archive, a replica, a dump) opens no value on its own.

Everything sealed names where it belongs. A wrapped data key is bound to the deployment, its own id, the key-encryption key's id and its scope; a sealed value to the deployment, its secret's id, scope, target, name and version and the data key's id. A ledger writer therefore cannot move one row's ciphertext into another row, or carry a row into another deployment. It can put back an older version together with its ciphertext: that is a rollback of the ledger, which nothing short of an outside record could tell, and this record names it as not prevented.

**What the keys protect, and what they do not.** The keys protect copies of the ledger: an archive, a replica or a dump opens no value without them. They do not protect against a writer of the live ledger, which billet already trusts for who receives what: such a writer can change which owner a workspace belongs to, or which repositories an access list names, and the values follow. The bindings above are defence in depth against a moved row, not a second authority over the ledger's own decisions.

The ledger names each key it was given (`secret_keys`), with a fingerprint that commits to it without revealing it (an HMAC of the deployment and the id under the key itself), and each key file carries the same fingerprint. So a key the ledger names and no file holds is refused as absent and never answered by minting another: the failure an empty CA directory taught, where a missing key read as no key would seal new values under a fresh one and orphan every old one. A damaged file, or another key under the id, is refused as not the key the ledger recorded, before anything reports it held, archives it, imports it or seals under it. At most one key is current. A rotation proves the current key is held as recorded, writes a new key's file durably, then in one transaction re-wraps every data key under it and makes the old one previous; no value is touched, and a new data key is wrapped only under a key whose file is read again at that moment. A key is retired only when the ledger proves no data key is wrapped under it, and its file is moved aside, never deleted, because `billet local recover` can bring back a ledger that still names it; a retirement cut short between its link and its removal is finished by the next. A key file is always durable before the ledger names it.

### Custody across backup, restore, a standby and a retirement

- **Backup**: `billet local backup` writes the ledger's archive as before, with no key in it, and an archive of the keys the ledger names to a directory of its own (`--secret-keys-to`; the packaged unit's is `/var/lib/billet/secret-key-backups`). The destination is refused, as the filesystem resolves it, when it is or is inside the ledger's archive, holds it, is inside the identity directory, or is or holds a deployment archive; `key export` is held to the same check. So no single copy of either directory carries both. A key archive is the key files as billet wrote them and a manifest naming the deployment and each file's digest, size and fingerprint, written under a staging name with the manifest last and published by a rename, so a crash never leaves a half-written archive under the name a later backup of the same keys uses; it is written once per set of keys, and one already there is verified, never trusted by its name. A retired key no file holds wraps nothing, so it is noted and left out rather than blocking the keys values still wait on. A backup of a ledger that names a key and was given nowhere to put it writes the ledger's archive and then fails, naming the flag. The off-site hop (`backup.s3`) does not carry key archives yet: an operator keeps them somewhere the ledger's archives are not.
- **Restore**: `billet local restore --secret-keys <archive>` verifies the key archive against the deployment before anything is installed, and imports exactly the bytes it verified once the restore is complete, under the restore's own exclusion, each key held to the fingerprint the restored ledger recorded. It then names any key the restored ledger needs that this host still lacks, an archive older than a later rotation's for instance. A failure there is reported over a complete restore and never returned as a failed one, whose remedy (`--abandon`) removes what the restore installed. Without `--secret-keys`, the restored ledger opens no value until `billet workspaces secrets key import` puts the keys back; an import judges every key before it writes any, and never writes over a key with other bytes.
- **Recover**: puts the ledger back over itself and leaves the keys where they are.
- **A standby**: an active/passive pair shares one ledger and keeps an identity directory on each host. A standby opens values after its promotion only if it holds the keys, so `billet workspaces secrets key export` on the active host and `key import` on the standby carry them, as the App key and the CA are carried by hand under the file identity backend. A controller that is missing a key runs on and opens no value sealed under it; `billet check` and `key status` name the key. `key init` and `key rotate` make a key on the host they run on, which may be a standby, and each says that the key exists there only until it is exported and imported on every other controller; tying them to the host that holds the controller claim is a follow-up. Under the store identity backend (`aws-ssm`) workspace secrets' keys are refused by name, as a workspaces App's key is (#991).
- **A retirement** archives the retiring host's identity directory whole into its root-only `retired/`, keys with the CA key; the survivor keeps its own copy.

### Outside sources (stage 3)

An outside source is a credential class of its own: a 1Password service-account token, stored sealed by billet, redacted on every path, used only by the control plane's sync, and never in any workspace's delivery union. A source is bound to a scope, and a declaration may name only a source registered at its own scope, so a repository's admin cannot point a reference at a deployment-wide token. The control plane runs 1Password's `op` CLI as a subprocess, with the token in its environment and never in its arguments; the Go SDK would add about 15 MB to every billet binary, every node included. A sync resolves every reference before it writes anything; any reference it cannot read (an authentication failure, a missing item, an empty or partial listing, a rate limit, anything it cannot classify) fails the whole sync, keeps every last good value, and reports it stale with the reason. A sync never deletes on absence; removing a secret is an explicit act. 1Password's limits are per day across the account (1,000 reads on its individual and family plans, 5,000 on Teams, 50,000 on Business) with an hourly limit per token as well ([1password.dev](https://www.1password.dev/service-accounts/rate-limits), read 2026-11-30), so a sync reads the remaining budget first and refuses one it cannot finish.

### Delivery (stage 4)

The guest pulls its secrets over vsock after the restore barrier has made the fork unique ([ADR-017](adr-017-workspaces.md)), authenticated by which jail's socket it arrived on, never by what it says; never through MMDS, which is capped at 51,200 bytes and readable by any process in the guest. Values land in memory-backed storage: environment variables in the agent's and an attached person's sessions, and each file a tmpfs file bind-mounted over its declared path, so its bytes are never on the workspace volume, never in the credential home, and never copied by a fork, whose file walk skips mount points. Values are wiped before a suspension is captured and delivered again after a resume's barrier.

### What this does not do, said plainly

- A secret's writer can run code in every workspace that receives it. The rules above refuse what is never legitimate; they do not make a writer trustworthy.
- Revoking a secret stops future deliveries and refreshes. It cannot erase a value a running workspace already read.
- Egress policy ([ADR-028](adr-028-host-enforced-egress.md)) is the only control on exfiltration by the agent, which holds every value it receives.
- A rotation re-wraps the data keys and does not replace them: whoever held an old key-encryption key and a copy of the ledger from before the rotation holds the data keys themselves. A rotation is no remedy for a key that leaked with a ledger; re-sealing every value under new data keys is a follow-up.
- The keys do not protect against a writer of the live ledger (see above).
- A golden holds no credential (ADR-017), so a golden's build needs credentials of its own that never enter the captured state; that is #518's.

## Measured

- What proves an admin through the workspaces App's `metadata: read`: [the workspace secrets record](../records/workspace-secrets.md), 2026-11-30.

## Rejected

**Names and paths from the vault.** A vault writer would decide what a workspace receives, at any path, under any name; the scope's admin would not.

**The key-encryption key in the ledger, or in the same archive.** A copy of either would open every value.

**Minting a key when its file is missing.** Every value sealed under the missing one would be orphaned, and the control plane would look healthy while it did.

**MMDS for delivery.** 51,200 bytes, and readable by any process in the guest.
