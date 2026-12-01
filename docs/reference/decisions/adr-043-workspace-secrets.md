# ADR-043: Workspace secrets

Accepted, 2026-12-01. Issue #1008, part of #520. Being implemented in stages: the store and the measurement of what proves an admin (stage 1), declarations through the API and the CLI (stage 2) and the 1Password source with its operator-run sync (stage 3) are built; delivery into a running workspace (stage 4) is not yet. Sealing and the custody of its keys are [ADR-039](adr-039-sealing.md)'s, which this record uses and does not restate.

## Context

A workspace runs an application's whole stack ([ADR-017](adr-017-workspaces.md)), and a real stack needs secrets: an application's `.env`, API keys a tool reads from the environment, credentials a script reads from a file. billet gives a workspace two credentials of its own, the agent's sign-in in the owner's credential home (#513) and a repository token (#512), and nothing else. The ways that are left (pasting into a terminal, baking into an image or a golden) put secrets where ADR-017 says they must never be: in a snapshot another workspace restores, in a log, in an image anyone holding it can read.

A secret's writer can run code in every workspace that receives it, whatever billet polices: a value in an environment variable or a file a tool reads is code for that tool. So the question is not only where a value is kept, but who may say which names and paths a workspace receives at all.

## Decision

### One store, one delivery path, and the mapping is billet's

billet keeps workspace secrets in the ledger, sealed, and delivers them to a workspace one way, through the workspace's one delivery stage (#976). Which names and paths exist, at which scope and for which repositories, is declared in billet, by someone billet has proved may write that scope. A value comes either from billet itself (written through the CLI or the API) or from an outside reference the declaration names (`op://vault/item/field`). An outside source supplies values and never names, paths or scopes, so someone who can write to a vault cannot plant anything the scope's admin did not declare.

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
- **An operator** on the controller host may declare at an owner's or a repository's scope through `billet workspaces secrets`, recorded in the audit as `operator <name>` and said plainly to be unproved by GitHub. An operator already holds the ledger and the use of its sealing keys, so this adds no power; it is how a deployment that runs no edge loads its secrets.

Through the edge's API (`/api/v1/secrets`), the person is the one GitHub's id in their session names, never a login the request carries, and every proof is by GitHub's ids:
- **Only a session signed in with GitHub.** A token billet minted is refused, and so is an issuer's session even linked to a GitHub account: what it sees is its issuer's grant, which can be more than the linked account sees.
- **A repository the person's grant does not see is none**, answered 404 before GitHub is asked about it: the workspaces App reaches private repositories the person may not know of, and a 403 or a 200 would tell them it exists.
- **What grants is proved before it is recorded**, and could-not-tell refuses with 503: a repository's declaration, value and removal each prove its admin again; an owner's declaration proves every repository it reaches, and a change to its reach keeps the repositories it names by GitHub's id without asking again and proves each one it adds by name, so a name taken since by another repository is that other repository, proved. The change is recorded only if the reach is still the one it was proved against, so a reach an operator or another request narrowed meanwhile is never restored (409). One request names at most 16 repositories. One person makes at most 60 secret requests a minute (429, before the query or the body is read), and their requests at most 200 reads of GitHub an hour, everyone's together 500 a window of billet's, so any hour of GitHub's, which may straddle two, holds at most 1,000 reserved, a fifth of the 5,000 GitHub allows an installation an hour, and beyond them only what requests still running at a window's end go on to read, at most 64 each: a resolution costs one read and a proof three, and a request reserves its whole cost before it asks anything, gives back what an early answer left unasked, and reserves nothing for a repository the person's grant does not see. So nobody can spend the installation's limit, which every workspace's token is minted through, nor rewrite values without end.
- **An answer names only the repositories the person's grant sees.** An operator may give an owner's secret a reach into a repository its owner never saw, and no answer names it; the owner keeps it by naming its id, or drops it by not, and an id the secret does not reach is kept as nothing, answered no differently, and a repository named to add is proved even when its id is kept, so no answer tells which ids it holds. A listing names a repository's secrets by the name the request resolved and proved.
- **Two targets serving one repository is could-not-tell (503)**, never a repository nothing reaches.
- **What only narrows an owner's own needs ownership alone**: removing it, or narrowing its reach. Setting an owner's value needs ownership alone too, because it reaches only the owner's own workspaces, each of which proves the owner may write to its repository when it is created or resumed, and again at every delivery (stage 4).
- **A token billet minted is refused on every secret route.** It was approved for a person's workspaces, and a secret's writer runs code in every workspace that receives it.
- **Another person's secret, and a repository's whose admin GitHub does not say the caller is, are answered as none.** A refusal GitHub's answer decided (a declaration, a value, a removal or a reach change) is recorded in the audit with the name and the scope the rules accepted, at most 30 a person an hour; a request the rules refuse is refused before GitHub is asked and records nothing, so nobody can grow the record by naming arbitrary repositories or by asking again.
- **A value is given or nothing is written.** A body with no value, or a null one, is refused; an empty value is `""`. A base64 value is standard, padded and has no line breaks. A body names each member once, spelled as the route reads it, since Go's decoder would otherwise match another case and keep the last of two, and gives none as null but a member whose absence the route reads (a value), since the decoder reads a null string as an empty one. An answer carries what the request's own transaction recorded.
- **A repository is named as GitHub spells it** when it is declared, and resolved again by that name for every later proof; one renamed since answers could-not-tell until an operator removes its secrets with `billet workspaces secrets remove`. The ledger refuses a repository's secret whose name GitHub could never have written, so an operator declaring one names it the same way, with `--scope-name owner/name`.

### What is refused whoever declares

One set of rules, in `internal/workspacesecret`, which a declaration and a delivery both apply:
- **Environment names**: a name that is not a portable variable's; anything starting `LD_`, `DYLD_`, `GIT_`, `BASH_`, `PYTHON`, `PERL5`, `RUBY` or `NODE_`; `PATH`, `ENV`, `HOME`, `SHELL`, `PROMPT_COMMAND`, `IFS`, `CDPATH`, `SHELLOPTS`, `BASHOPTS` and `ZDOTDIR`; and any name billet sets (`BILLET_*`, `GH_TOKEN`, `GITHUB_TOKEN`). Compared without regard to case.
- **File paths**: an allowlist of two roots, the checkout (a relative path, `api/.env`) and one billet-provided directory in the home, `~/.billet/secrets/`. Within them, a `.git` component anywhere, `.` and `..`, an absolute path, a control character and a backslash are refused, and a file a tool executes or reads as configuration on entry or on build (`.envrc`, `Makefile`, `.npmrc`, a shell's startup file, a compose override, `.devcontainer.json` at the checkout's root, anything under `.husky/`, `.githooks/`, `.vscode/` or `.devcontainer/`) only when the declaration names that exact path and its scope's admin confirms it. Outside the two roots, a short list of exact paths tools read where they are (`~/.ssh/config`, `~/.aws/config`, `~/.aws/credentials`, `~/.kube/config`, `~/.npmrc`, `~/.netrc`, a shell's startup files and `~/.gitconfig`) is accepted on the same confirmation, which is how this record reads #1008's confirm-required list. Whether a path crosses a symlink is the guest's to refuse, because only the guest sees its filesystem.
- **Bounds**: a path is at most 1024 bytes, which both engines can index beside its scope; an environment value is at most 32 KiB with no NUL byte, a file at most 1 MiB, and everything one workspace receives at most 4 MiB and 1,024 names, counted after precedence (the rows weighed for them bounded at three a name), a union past either refused whole before any ciphertext is read. A value never made is no value, where an empty one someone made is. None is a metadata service's cap, because no value travels through one.

A workspace's union is read in one statement that also reads the workspace's eligibility and its scopes from its own row, a workspace counted open only in a state billet writes as open, so no termination committed in between makes a result that held at no instant; only the winners' ciphertexts are then read, by id and the version chosen together, so a value replaced in between is not read at all and the resolution is answered as one to ask again. The union is counted exactly, each value's length taken from its ciphertext and padding. A value billet cannot deliver (its data key gone, a target the rules refuse now, a state billet does not write, an unset row that carries anything, a value at version zero) is refused for its name, never replaced by a wider scope's value of the same name; only a declaration with no value at all competes for nothing. A repository's secret and a list grant only under the selected policy, and an organisation's every repository only under all, so a policy billet does not write grants nothing. Two winning files where one would be the other's directory are both refused. A value is recorded only in the row of the declaration it was sealed for, the scope, target and name compared, since another declaration of the scope shares its data key and could share its version. A winner whose row is not in the shape billet writes (an id that is not 32 lowercase hexadecimal digits, a ciphertext of no whole base64 quanta, more than two characters of padding, or a length no value of its target seals to) is refused for its name before anything is fetched, and the winners' ciphertexts are read in bounded batches. An access list names repositories in GitHub's own letters, one byte a character, so the list packed in one statement is cut in the same places by the database as by billet.

### Sealed through billet's one sealing

Each value is sealed through `internal/sealing` ([ADR-039](adr-039-sealing.md)) under its scope's data key in the `workspace-secrets` domain, the scope being that data key's owner there by its kind and GitHub ids (`repository:<id>`, `owner:<organisation>:<user>`, `organisation:<id>`), so a shred of the scope's data key destroys every value of the scope at once. A value is bound to its declaration's id, target and name and to the version it is (`workspacesecret.SealedFields`, the one list the sealer and every opener build its place from), so a ciphertext moved to another row, another name or an older version does not open.

**Sealed before the ledger's transaction, recorded only if nothing moved.** `app.SealSecretValue` holds the value to its target's bounds, takes the scope's data key (made when the scope has none, as ADR-039's prepare-and-commit makes every data key), seals the next version, and only then records it (`alloc.PutSecretValue`), which writes it only while the declaration is still at the version it was sealed against and the scope's data key is still the one it was sealed under; otherwise nothing is written and the value is sealed again against what holds now, at most three times. No write holds the single writer slot while a key-management service is asked anything. A removal erases the ciphertext from the declaration's row; the keys, their rotation, their custody across backup, restore, a standby and a retirement, and crypto-shredding are ADR-039's.

**The audit is this record's own** (`workspace_secret_events`): every declaration, value, removal and access change, and every refusal, written in the transaction of what it records, with names and never a value. The keys' events are sealing's.

### Outside sources (stage 3)

An outside source is a credential class of its own: a 1Password service-account token, sealed by billet under its scope's data key, redacted on every path, opened only by a sync, and never in any workspace's delivery union. It is bound to an owner's or a repository's scope, never an organisation's, and a declaration may name only a standing source registered at its own scope, so a repository's admin cannot point a reference at a token another scope registered. The token is sealed bound to the source's id and its version under field names no value's binding uses, so a token never opens as a value nor a value as a token, though both are under the scope's one data key. A source is removed only once no standing declaration names it, and its removal erases the token from the ledger.

**A reference is billet's grammar, by ids.** `op://<vault id>/<item id>/<field>` reads one field with `op read --no-newline`, and `op://<vault id>/<item id>` reads a document item's file with `op document get <item id> --vault <vault id>`, which prints to standard output ([read](https://developer.1password.com/docs/cli/reference/commands/read/) and [document](https://developer.1password.com/docs/cli/reference/management-commands/document/), read 2026-12-01). Ids are 26 lowercase letters and digits; names are refused, so renaming an item in the vault never moves a reference. Query parameters (an attribute, an OTP) and nested paths are refused.

**`op` is run as one closed, bounded reader** (`internal/onepassword`): named by an absolute path and never looked up; an environment built from nothing but `PATH=/usr/bin:/bin`, a private `HOME` and `XDG_CONFIG_HOME` removed afterwards, `LC_ALL=C` and the token in `OP_SERVICE_ACCOUNT_TOKEN`, never in its arguments; standard input and standard error the null device; in a process group of its own, killed whole before op is reaped, so the group's id is still its own and no other's; on macOS, where a group's kill missed a process forked as it was delivered (2026-12-01), it is killed again until op alone is left, and after the reap a signal that sends nothing must find the group gone, or the value is withheld. A read answers a value only when its output reached its end within the read's time before anything was killed, and op then exited 0 having written something within the bound (1 MiB, a file's): an end of file is the proof nothing op started can still write into the value, so a read whose output something op left still held at the read's time is unread, never a value cut short. Anything else is unread, never an absence. The Go SDK would add about 15 MB to every billet binary, every node included.

**A sync is recorded whole or not at all.** It reads every reference its source's declarations name, holds each value to its target's bounds, compares it with the value held now (one at a time, never every ciphertext at once), seals each that changed as its declaration's next version, and records them in one transaction. That transaction records them only over the source's revision the sync read: every token replacement, every declaration naming the source added or removed, and every recorded outcome takes the revision further, so a sync, whole or failed, is never recorded over a source it did not read, and a late outcome never overwrites a newer one. It also refuses values under a data key that is no longer the scope's, so a shred while a sync read is never followed by a value nothing opens. A sync that cannot read every value (a token that does not open, a reference it does not read, a read with no value, a value past the bound or not one its target holds) writes no value, keeps every last good value, and marks the source and its current values stale with billet's own words for why, from a closed set naming the declaration by id, never a word op wrote. A sync never removes on absence; removing a secret is an explicit act. A stale value is still delivered: it is the last value the source gave, and a workspace without it would fail where one with it works.

**A sync is the operator's to run, and bounded.** `billet workspaces secrets sync <source> --op <path>` reads once per declaration, and a source is named by at most 256 standing declarations, refused at the 257th. 1Password's limits are per day across the account (1,000 reads on its individual and family plans, 5,000 on Teams, 50,000 on Business) with an hourly limit per token as well ([1password.dev](https://www.1password.dev/service-accounts/rate-limits), read 2026-11-30). billet does not read the remaining budget before a sync: how `op` reports it was not measured, and a sync that runs out reads no value for the rest, which is the could-not-tell above and keeps every value. A scheduled sync in the controller, an import that proposes declarations from a vault, and source routes in the API are later work.

**Pinned to documentation, not measured.** No 1Password account was available to billet's tests: how `op` answers a missing item, an expired token or a rate limit is not measured, and billet does not tell them apart; each is a read with no value. A real account's run is owed before a deployment relies on it, and the live test that would run one is not written yet.

### Delivery (stage 4)

A workspace's secrets reach its guest through the workspace's one delivery stage (#976), shared with the repository token (#1001) and the credential home (#513): after the fork is recorded proved unique and released (#938), memory-backed, never in a golden or a fork, and wiped before a suspension is captured. A delivery is a kind of `nodeapi.WorkspaceDelivery`, which the plane, the node and the guest each refuse until its kind is defined; never MMDS, which is capped at 51,200 bytes and readable by any process in the guest.

### What stage 1 guarantees, and what it does not

Guaranteed, each by a check that refuses rather than proceeds:
- A value opens only under its scope's data key and only for the declaration, target, name and version it was sealed for.
- A value is recorded only against the version and the data key it was sealed for, so two writers never record the same next version and a shred is never followed by a value nothing opens.
- A value past its target's bounds, or written for a declaration whose value is a reference's, is refused before anything is sealed.
- A workspace receives only the union for its owner and repository, the narrowest scope winning by name, and nothing once it has ended.
- No byte of a value is rendered by any formatting path the toolchain has, an unexported field and a verb that does not fit included.

Not guaranteed, and said so:
- A writer of the live ledger is trusted for who receives what; a rollback of a value and its ciphertext together is not detected.
- Declarations and values reach the store from stage 2, through `billet workspaces secrets` and the edge's API; nothing delivers a value into a guest until stage 4.
- A value set through the API passes through the edge's JSON decoder, whose copy of it is a Go string that is not cleared; it lives in the control plane's memory until it is collected.

### What stage 3 guarantees, and what it does not

Guaranteed, each by a check that refuses rather than proceeds:
- A reference names only a standing source of its own scope, an owner's or a repository's, and at most 256 declarations name one source.
- A token opens only as its source's token at its version, never as a value, and is never in a delivery union, a listing, an error or the audit; it is read from a file or a pipe, never typed at a terminal where it would be shown, and never an argument.
- A failure is recorded in billet's closed words, naming only a standing declaration of its source, and only under the data key its token opened under; a key that could not be reached is could-not-tell, and records nothing.
- A sync is recorded only over the revision it read and the data key its token opened under; a late one, whole or failed, writes nothing.
- A sync that cannot read every value writes no value and removes none.
- A value read from a source is held to its target's bounds before it is sealed; `billet workspaces secrets set` and the API refuse to write a reference's value.

Not guaranteed, and said so:
- How `op` behaves against a real account is documentation, not measurement.
- A token, once opened for a sync, is a Go string in the operator's process and in op's environment for that sync, and is not cleared.
- A process op starts that leaves its process group survives the read, the token in its environment; so does op itself if the billet process running the sync is killed mid-read, until op exits on its own.
- An op that closes its output before it exits is ended at its output's end, and that read is unread, its value kept and stale: seeing op exit without reaping it would need `waitid` with `WNOWAIT` on Linux and a kqueue on macOS, for a behaviour 1Password's documentation does not describe.
- macOS answers a kill of a group whose one member is op, exited and unreaped, with EPERM (measured 2026-12-01, macOS 27, `TestOnMacOSTheOnlyZombieLeaderIsSeen`), so billet takes EPERM as an empty group only when the process table (`kern.proc.pgrp`) says the group is op alone, exited; any other refused kill withholds the value, and op itself is then killed alone so the reap never waits on it.

### What this does not do, said plainly

- A secret's writer can run code in every workspace that receives it. The rules above refuse what is never legitimate; they do not make a writer trustworthy.
- Revoking a secret stops future deliveries and refreshes. It cannot erase a value a running workspace already read.
- Egress policy ([ADR-028](adr-028-host-enforced-egress.md)) is the only control on exfiltration by the agent, which holds every value it receives.
- A golden holds no credential (ADR-017), so a golden's build needs credentials of its own that never enter the captured state; that is #518's.

## Measured

- What proves an admin through the workspaces App's `metadata: read`: [the workspace secrets record](../records/workspace-secrets.md), 2026-11-30.

## Rejected

**Names and paths from the vault.** A vault writer would decide what a workspace receives, at any path, under any name; the scope's admin would not.

**A key store of this feature's own.** Browser contexts (#1023) seal too; one sealing is ADR-039's, and a second copy would be the one that is wrong.

**Sealing inside the ledger's transaction.** A key held in KMS is a network call, and a write transaction holds the single writer slot (#1058).

**MMDS for delivery.** 51,200 bytes, and readable by any process in the guest.
