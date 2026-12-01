# ADR-035: An HTTP API on the control plane, behind an edge of its own

Proposed, 2026-11-29. Issue #968, with #969's sign-in ([ADR-036](adr-036-sign-in.md)). The first read-only slice (jobs and one job) is built; statistics, logs, test results, alerts, nodes and leases, settings and every mutation follow, each in a pull request of its own.

## Context

The app (#519), and later the CLI and the MCP server (#517) acting for a signed-in person, need to read the control plane over HTTP. Until now nothing on it was browser-reachable: an operator read the ledger through commands on the controller's host, and #28 kept every HTTP view behind the loopback or mutual-TLS listeners. [ADR-017](adr-017-workspaces.md) proposes revising that rule for five public endpoints (sign-in, the preview edge, the OAuth callback broker, MCP and attach), and it is still only proposed, so it permits nothing yet. An API a browser calls is a public endpoint too, and this record is what permits it.

## Decision

**One edge, a listener of its own, off by default.** `server.edge` names an address the controller serves sign-in and the API on, and nothing else of billet's: the node wire, its enrollment listener and the metrics endpoint stay where they are. It is the first piece of ADR-017's edge, so when that record is accepted its other endpoints share this listener and its origin rather than adding another. An absent block serves nothing.

**Loopback unless asked, and HTTPS off it.** The address is a literal loopback address unless `allow_remote` is set, as `server.metrics` is, and on any other address billet serves TLS itself from the certificate and key the block names; plain HTTP is only for loopback, behind a proxy on the same host that terminates TLS. The control plane's unit runs with no capabilities, so the edge takes a port above 1023 or sits behind such a proxy, and the unit is not widened for it.

**The public origin is configured, never read from a request.** `public_url` is the origin people and programs reach the edge at, as a browser writes it in an `Origin` header: no default port, no path, query, fragment or user, an address in its one spelling. The sign-in redirect, the cookies' `Secure` and `__Host-` prefix and every mutation's `Origin` check are pinned to it. A request's `Host` header is the caller's to choose and decides nothing.

**Served by the controller only.** A session is a ledger write, and the claim's epoch fences every write, so only the controller serves the edge; a standby serves nothing and a load balancer finds the controller by `/healthz`. It is assembled as `Controller.ServeEdge`, after the authority is published and before scheduling, and takes and gives no proof because nothing schedules through it. An edge that cannot be served (its address in use, its certificate or a secret unreadable) is logged at Error and does not stop the control plane, as an alert destination's address does not: scheduling matters more than sign-in.

**What a private team does.** It leaves `allow_remote` off and reaches the edge over its own network, a VPN or an SSH tunnel to the loopback address, or puts its own proxy in front. MCP clients that connect from a hosted assistant's own cloud cannot then reach it, which the team accepts or exposes the edge alone for.

### What authenticates a request

**Only the start of sign-in, the health check and the schema are anonymous.** `/auth/github/start`, `/auth/oidc/{name}/start` and their callbacks are how a person gets a session, `/healthz` answers whether this process serves, and `/api/v1/openapi.json` is the same document the repository commits. Every other request carries exactly one credential, and a request carrying two (a session cookie and a bearer token, or two session cookies) is refused before anything is read.

**A browser carries a session cookie; a program carries a bearer token.** A session comes from signing in (ADR-036) and travels in a `__Host-` cookie, `HttpOnly`, `Secure` on an https origin and `SameSite=Lax`. A program presents `Authorization: Bearer` with a token from an OpenID Connect issuer the deployment is configured to trust. Ambient cookies never authenticate a program, and a bearer token is never handed to a browser. MCP's own authorisation server and personal tokens are #517's, and will be bearer tokens bound to the person who minted them, held to these rules. (2026-11-30: [ADR-041](adr-041-workspaces-for-their-owners.md) is that server: opaque tokens kept as hashes, each bound to one resource, and its anonymous routes served only when `server.edge.tokens` asks for them.)

**A browser cannot be made to send a command.** Every request a session cookie authenticates that is not a read must carry the exact public origin in `Origin` and the session's CSRF token in `X-Billet-CSRF`, whatever route it is for, so a mutation added to the API later is held to it without anyone remembering to. The token is set at sign-in in the one cookie the app's script may read, and the ledger keeps only its hash, bound to the session it was issued with. Signing out is such a mutation, and it checks the origin before it changes anything, with or without a session.

### Authorisation

**Every request is authorised for what it names, and the unit is the repository.** A person sees a repository the deployment serves (an organisation target's repositories, or a repository target's one) that GitHub says they may see through the sign-in App, or, signed in through an issuer, that the issuer's static grant names within what is served. The list skips every row they may not see. One job is authorised on its own row before anything else of it is read, and a job they may not see answers exactly as a lease that does not exist, so leases cannot be probed and a read failure on another repository's job says nothing. A job whose repository was never recorded is nobody's to see.

**Could-not-tell is never yes.** A ledger read that fails, a GitHub read that does not answer and an issuer that cannot be asked each refuse the request with 503, never allow it and never read as "not allowed". A job's record is read strictly for the API: a part the ledger could not read refuses the request rather than being worded into an answer. A part the ledger holds but this billet cannot decode (a codec it does not read, a body that does not parse) is different: reading it again changes nothing, so it is answered as that part's null with the reason, labelled could-not-tell as the operator's report labels it, and never as a job without it.

**What a repository reader is shown.** The record is the one `billet jobs show --json` prints, from the one read path both share (`internal/jobrecord`), without what can belong to another job, names the deployment's machinery or is the operator's alone: `run_id`, the run the lease was assigned, which for a pooled lease can be another repository's job (`github_run_id`, the run that started, is kept); `request_id`, the assignment's runner request; `launch_incarnation` and `holder_incarnation`, which name node processes; `window`, an operator's question the API does not ask; and every test case's `message`, which is what the job wrote to a file past GitHub's masking and can hold a secret a test printed. These are `jobrecord.WithheldFromReaders`, the one list the encoding and the schema both read. The guest's own report is shown labelled as the guest's, as it is to an operator, and nothing decides from it.

**The list pages without leaking.** It reads the ledger newest assignment first a page at a time and applies the caller's scope and their narrowing (repository, workflow, tier, window) to each row, so a narrow scope is never a silently truncated page; a scan that reaches its budget answers a short page with a cursor. The cursor is sealed under a key the process drew, because it names the last row read, which can be a job the caller may not see; a cursor from before a restart is refused and the list begins again.

### How the API is described

**The Go types are the schema.** `scripts/openapigen` writes `internal/api/openapi.json`, an OpenAPI 3.1 document, from the API's route table and the types its answers are, with their doc comments as descriptions and every refusal the edge or the route can give. The binary embeds the file and serves it; a test fails when the committed file is not what the types generate, as `sqlc diff` holds the queries; and the API's tests check every answer they get against the document, its objects closed to members it does not name. The app's client is generated from that document. A document written by hand would be a second copy of every field.

## Rejected

**The node wire's listener with a path that needs no certificate.** It would put a browser-facing surface inside the trust boundary the fleet relies on, and share its connection budget with anonymous callers, which ADR-017 and the bootstrap listener exist to avoid.

**A cursor that is only signed.** It would still show a caller the lease and time of a row they may not see.

**Serving the API from a standby.** Reads would work on PostgreSQL, but sessions are writes, and two edges whose session writes one can refuse is two behaviours behind one address.

**Asking GitHub for a job's steps on each request.** Any signed-in browser could spend the scheduler's installation budget. The detail carries the guest's step marks and the lease's own phases; GitHub's steps can come later behind a budget of their own.

## Amendment, 2026-12-01: previews

The edge also serves a workspace's previews (ADR-040), on the same listener and a domain of their own, with that domain's wildcard certificate chosen by SNI. A request whose host is a preview's (`p<port>-<workspace id>.<domain>`) goes to its guest, outside the control plane's routes, headers and bounds; that is the one place the edge routes by `Host`, which must agree with the connection's SNI. Every other request is the control plane's whatever its `Host` says, and a preview's cookie never reaches the control plane's origin.
