---
name: billet-security
description: "Load when touching anything that reads or writes a key, token or credential (the App key, the DSN, JIT registrations, connector tokens, cache bearers, AWS credentials), any code path that destroys compute or signals a process, any provider's untrusted-work gate, a redaction method, the upgrade root or a root-owned evidence file, or the systemd units' hardening."
---

# Security

## What this area is

billet holds a GitHub App private key per organization target, and one for every repository target that does not share another's App with `app:` (so as few as one per account), that can mint tokens for a whole organization, or for the repositories an installation selects through `administration: write`, the only permission GitHub offers for registering a repository's runners and a far wider grant than the organization one (used for registration and nothing else, disclosed at creation, installed on the repositories billet serves rather than every one the owner has, and every token billet mints for a repository target narrowed to that one repository, #978); a node-wire CA, per-job runner registrations (JIT configs), per-guest cache bearers, an optional TLS interception CA, and on cloud nodes AWS credentials that can create and destroy machines. The threat model is stated in the README: billet is not a sandbox for untrusted code, and a job can affect the host it runs on unless the backend is a real boundary and the network is its own. Everything here exists because a quiet mistake with one of those credentials is expensive and invisible.

Each invariant below is one line here and stated in full, with the incident or measurement behind it, in the reference file its group names. Read the reference before changing anything the invariant covers.

## Invariants

### Privilege, trust and destruction: [references/privilege-and-trust.md](references/privilege-and-trust.md)

- **A terminal in a job's VM is offered only on a trusted tier, and whatever passes through it is the guest's.**
- **A browser starts only on a fork made unique, as an account of its own with its sandbox on, and nothing it shows or is typed into it is logged (#1021, ADR-042).**
- **The SSH gateway admits the triggering user of the attempt a job ran in, with write access now, by a key their GitHub account lists, and carries that identity only in the proved key's Permissions (#744, ADR-038).**
- **The server is unprivileged; the node is a root custodian.**
- **Trust belongs to a pool, not to the assignment that scaled it up.**
- **Untrusted work needs a real boundary and a network of its own, and each backend answers differently.**
- **A guest's network policy is keyed by its interface and its own resolver socket, never by anything it wrote.**
- **A workspace is reached only by a socket the node makes inside its namespace, to a preview port, and the host proves both refusals before the VMM starts (#510).**
- **A workspace's checkout is read by git as its owner, never root, running nothing its repository configures, and only the node's provider may freeze it (#1039).**
- **A guest reaches its storage network only by a mark its own rules set and the role's guard admits, and only a listed guest has one (#513).**
- **A Bedrock role is assumed with an external id billet derives from the deployment and the owner, never one the caller chose (#513).**
- **A registration proves who you are; only a command proves what you may do.**
- **Destruction is scoped by deployment identity.**
- **Never signal a pid you have not proved is still yours.**
- **Giving away a hard link gives away the inode.**
- **Privileged operations go through a descriptor, never a pathname.**
- **A Mac join never runs billet as root.**
- **The IAM grants have no delete where the credential would sit beside what it could destroy.**
- **Root-created identity artefacts are handed back to the service account by descriptor, named, never walked.**

### Secrets: [references/secrets.md](references/secrets.md)

- **The JIT registration is never in argv and never in a log.**
- **Nothing the guest wrote is ever quoted into a billet error.**
- **A deployment on a token broker holds no App key, and every path that wanted one says so (#557, ADR-025).**
- **Every type that holds a credential redacts itself, on a value receiver, and the table proves it by mutation.**
- **The ledger's connection string and the App key are types of their own, and an unparsable DSN's error quotes nothing pgx wrote.**
- **A failed fetch names the URL it was on, and after a redirect that URL is signed.**
- **A typed nil satisfies an interface and panics on use.**
- **A connector token is a bearer credential and travels in the environment, never argv.**
- **The converge action's credentials land in files or the environment, never argv, and its cleanup removes only what the run created.**
- **The metrics endpoint is loopback unless asked for, and the profiler is loopback only.**
- **A flight-recorder snapshot is the service account's alone, and the recorder removes only names it writes.**
- **An alert destination's address is a credential: the config names where to read it, and nothing billet writes quotes it or the destination's answer (#537).**
- **A credential home's key and a model credential reach one guest's metadata and nowhere else, and only `Document` renders them (#513).**
- **A repository token reaches one guest's metadata, one repository and an hour, and the guest's helper answers git for https://github.com alone (#512).**
- **A workspace's clone is authenticated by the guest's credential helper alone, so its repository token reaches no argument, environment, URL or `.git/config` (#1150).**
- **A workspace's secrets reach one guest's receiver over vsock, never its metadata, a disk or a log, and only beside a token GitHub's proof minted (#1008).**
- **An EFS home's credential is minted by the control plane for one owner's access point and an hour, reaches one node's memory and never its guest, and a file system without billet's deny-only policy is refused (#1176, #1177).**
- **A 1Password service-account token is sealed under its scope's data key, opened only by a sync, and reaches only `op`'s environment (#1008).**
- **A credential the node wire carries renders redacted everywhere but on the wire, and nothing logs a command whole (#1001).**
- **What billet keeps at rest is sealed for its owner and row under a key the ledger never holds, and a key the ledger names is never answered by minting another (#1024).**
- **A browser context's profile is sealed on the plane as it arrives, a node and a store each hold none of its keys, and a deleted context never has a data key again (#1023).**

### Cache credentials: [references/cache-credentials.md](references/cache-credentials.md)

- **A cache bearer lives exactly as long as the compute it belongs to.**
- **Interception terminates TLS for one host and serves three methods.**
- **A cache publishes only what the ref GitHub proves may write, and reads are the pool's (#226, ADR-013).**
- **The Git proxy holds a job's GitHub credentials for exactly one request.**
- **No cache bearer is written where a job can read it after the fact.**
- **The Actions runtime token is read for one claim and nothing else (#948).**

### The edge: [references/edge.md](references/edge.md)

- **Only the start of sign-in, the health check and the schema are anonymous, and a request carries exactly one credential.**
- **Authorisation is per repository, decided before a job is read, and an unauthorised job is a job that does not exist.**
- **Could-not-tell refuses as 503, never yes and never no.**
- **The ledger keeps hashes of what a browser holds, and nobody's GitHub token.**
- **A browser cannot be made to send a command.**
- **Revocation ends what a session authorised.**
- **A cursor shows nothing of the rows it passed.**
- **What a repository reader is not shown is one list.**
- **An issuer is three answers, its keys expire, and nothing holds a lock across a request to it.**
- **A proxy's assertion is never a credential on its own, and holds a session it made on every request.**
- **A link is written only after GitHub proves the account in a flow begun from, and returning to, the session it links, and an issuer's grant follows its row.**
- **Every credential renders `[redacted]`.**
- **A shared read recovers its own panic, and backs off from it.**
- **A preview is its owner's, on an origin of its own, and carries none of billet's credentials to its guest (ADR-040).**
- **A preview's guarantee is where it is served, its stripping defence in depth, and a front end's breach is counted and said, never refused (ADR-045).**
- **A terminal in a workspace is its owner's, proved again by GitHub's ids when it opens and at every recheck, and refused before its upgrade (ADR-040).**
- **An application's sign-in is brokered only to the session that started it, and the edge sends no code of its own to itself or a preview (ADR-040).**
- **A guest's preview URLs are origins alone, and its own.**
- **The edge's own tokens are hashes, act for a GitHub person by id, and are bound to one resource (#517, ADR-041).**
- **A registration writes nothing, and consent is bound to its session and its exact request; nothing is redirected before the person decides, and the approval pages send their origin.**
- **The device grant is the command line's alone, behind a confirmation naming what asked.**
- **MCP takes only a token minted for it, and the SDK decides nothing.**
- **In-flight token grants are held apart from sessions.**
- **A browser session's CDP is its application's, carries nothing of the request but the WebSocket key, and answers the client with the edge's own 101 (#1022).**
- **An application's key is a hash, the API's alone, permits only its scopes and no person's route, and its revocation ends what it is running (#1025, ADR-044).**

### Root-owned evidence: [references/host-evidence.md](references/host-evidence.md)

- **The upgrade root is a trust boundary, proved through descriptors before any lock, and the executable a guard records is verified by digest and never run.**
- **The role runs a guard's recorded executable only after the fallback module proved it, and holds under a name the driver chose.**
- **The node's registration record is root-owned evidence under the node unit's own runtime directory, and it is judged on the descriptor that is read.**
- **The endpoint receipt is root-owned evidence, and the migration signals only its own subprocess.**
- **The node's ending record is root-owned evidence that gates every node start, and only root under the node's own lock may acknowledge past it.**

Measured facts for this area, dated: [references/measured-facts.md](references/measured-facts.md).

## Checklists

**A new type that holds a credential.** It redacts itself on every rendering path, on a value receiver, and joins the mutation-verified redaction table ([references/secrets.md](references/secrets.md)). It never reaches argv, a log or a file the guest controls.

**A path that destroys compute or signals a process.** Scope it by deployment identity and signal only a pid proved still yours ([references/privilege-and-trust.md](references/privilege-and-trust.md)).

## Where the tests are

- `internal/awscreds/*_test.go` and the provider clients' redaction tables; `internal/github`'s `App` redaction tests.
- `internal/provider/firecracker/*_test.go` (pid proof, chown scope), `internal/lifeops/*_test.go` (descriptor rules, link counts).
- `internal/nodeplane/*_test.go` (JIT entitlement, register-before-decode with a counting body), `internal/e2e/wire_test.go`.
- `actions/convergefleet_test.go` (credentials 0600 and exported, environment lines never in argv, pins appended, `ssh-keyscan` never run, cleanup scoped to the run's marker).
- `internal/provider/codebuild/*_test.go` (never echoes its registration, `TestTheSweepNeverDecodesAValue`), `internal/provider/tart/*_test.go` (`Accepts` and the flag builder), `internal/provider/ec2/*_test.go` (metadata options, endpoint scheme).

## Related skills

`billet-identity-and-ca` (the App key and the CA in detail), `billet-providers-local` and `billet-providers-aws` (each backend's boundary), `billet-storage-and-cache` (cache trust), `billet-lifecycle` (the units' hardening and ownership repair).
