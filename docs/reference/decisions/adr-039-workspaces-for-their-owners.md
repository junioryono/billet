# ADR-039: Workspaces for their owners: an authorisation server, MCP and `billet ws`

Proposed, 2026-11-30. Issue #517, building on [ADR-017](adr-017-workspaces.md) (workspaces), [ADR-035](adr-035-control-plane-api.md) (the edge and its API) and [ADR-036](adr-036-sign-in.md) (sign-in). Built: the authorisation server, the workspace routes, the MCP endpoint and `billet ws`, proved end to end on the simulated backend; a workspace a person creates runs on real hardware once Firecracker's side lands (#976), and `billet ws attach` reaches a terminal once the edge's relay does (#511).

## Context

ADR-017 says a workspace's owner reaches it from their own terminal and from their agent's tools, through MCP, and that MCP clients authenticate with scoped bearer tokens through an authorisation server billet's sign-in provides, never with ambient cookies. ADR-035 left those tokens to this record. Until now a person could sign in at the edge and read jobs; nothing minted a token for a program acting for them, nothing served MCP, and only an operator on the controller's host could create, list or remove a workspace.

A hosted assistant adds the hardest constraint: it connects to an MCP server from its own cloud, registers itself with the server's authorisation server (OAuth 2.0 Dynamic Client Registration) and has the person approve it in a browser. It holds no credential of billet's beforehand.

## Decision

### Who may act on a workspace

**A workspace is its owner's by GitHub's id for them, never by a login.** Every route and tool authorises the request's person against the workspace's recorded `owner_id` (migration 88): another person's workspace, one from before ids were recorded and an unknown one answer exactly alike, and a read that failed is could-not-tell, which says nothing of whose it is. A login can be renamed and given to another person, so a create also refuses when GitHub resolves the owner's login to anybody but the person who signed in.

**What grants new access is proved again; what reads or stops one's own is not.** A create, a fork and a resume each lead to a repository token minted into a guest, so each is proved through the repository's workspaces App (#512) at the request, by the ids recorded, refused on GitHub's refusal and on could-not-tell. Attach is held to the same proof (agreed with #511). Listing, showing, suspending and removing need ownership alone, so an owner who lost access, or a GitHub that does not answer, never keeps anybody from stopping their own workspace, and an ex-member sees only their own rows.

**Only a GitHub person acts on a workspace.** An issuer's subject (ADR-036) has no GitHub id, so it is refused until a person's identity at an issuer can be linked to a GitHub one (#969 carries that, Cloudflare Access's included).

### The authorisation server

**Off unless `server.edge.tokens` asks for it, and only with GitHub sign-in.** Its routes are anonymous by nature (a client registers before anybody approved it, and exchanges a code with no session), so this record adds them to ADR-035's anonymous list, and only for an edge that configured them: an automatic upgrade adds no anonymous route to an existing edge.

| Route | Who |
|---|---|
| `GET /.well-known/oauth-authorization-server` | anyone: the server's metadata (RFC 8414) |
| `GET /.well-known/oauth-protected-resource/mcp`, `/api/v1` | anyone: each resource's metadata (RFC 9728) |
| `POST /oauth/register` | anyone: a public client registers (RFC 7591) |
| `POST /oauth/token`, `POST /oauth/revoke` | a client holding a code, a refresh token or a device code |
| `POST /oauth/device_authorization` | billet's command line alone |
| `GET`, `POST /oauth/authorize` and `/oauth/device` | a signed-in GitHub person's browser |

**A registration writes nothing.** A registered client's id is its registration (its name and its redirects, encoded), read again and held to the same bounds at every use: at most four redirects, each https or a loopback http, no user and no fragment. So an anonymous request cannot grow the ledger. An id is not signed, because integrity would protect nothing: anyone may register any redirect. What protects a person is the consent page.

**Consent is explicit, on this origin, and bound to its request.** A person with no session is sent to sign in and back. The consent page names the person, the client's claimed name (labelled as the client's claim), the origin the approval is sent to, the resource and the scope. Its form is posted with the public origin in `Origin` and a form token that is an HMAC, under the edge's process key, of the session and a digest of the exact request: a page shown to one session, or for one request, approves no other. Its policy allows posting to this origin and to the redirect's, since a browser holds a form's redirect to `form-action` too. PKCE with S256 is required, and a code lives a minute, is spent by its first exchange (a failed one included) and is bound to its client, redirect, verifier and resource.

**The device grant is the command line's alone, behind a confirmation that names what asked.** `billet ws login --device` serves an SSH session, a headless host and a workspace itself: the command shows a code, and the person enters it in a browser anywhere. A device code is phishing's favourite shape, so no registered client may use it, a typed code only shows a confirmation naming billet's command line, the address its request came from as the edge saw it (a proxy's, when one is in front, since no forwarded header is trusted) and when it asked, with "approve only a code you started yourself, just now"; approval is a second post. Codes live ten minutes and are held in memory, at most 1024 at once and eight per requesting address: many addresses filling the table delay device sign-in and never the loopback sign-in. Five unknown codes from one session in a minute stop its lookups for the rest of it. A poll faster than the interval answers `slow_down`.

**Tokens are opaque and kept as hashes, and need no GitHub credential.** An access token (`bat_`, an hour) and a refresh token (`brt_`, `refresh_lifetime`, 30 days by default) are 256 random bits each, kept in `edge_tokens` (migration 89) only as SHA-256, as sessions are; a copy of the ledger authorises nobody. A token acts for the GitHub person who approved it, by their id, and what it authorises (their own workspaces, with the workspaces App proving every new grant of access) is decided without their GitHub token, so a controller's restart does not end a token as it ends a GitHub session. A token is bound to the one resource it was approved for: an `/mcp` token is refused by the API and an `/api/v1` token by MCP, and a token never reads jobs, which are read by what a person may see. Each refresh rotates both tokens, fenced on the refresh token presented; a refresh token a rotation already replaced, presented again, ends the whole grant, because a replay and a client racing itself look alike. The command line takes a lock around its refresh so its own parallel invocations never trip that.

**A token ends with its person's access.** Its row is read at every request, so a revocation is refused on the next one. GitHub ending a person's session at a recheck (their token refused, or no served repository left) ends every token of theirs. `billet sessions` lists tokens beside sessions, and `revoke` takes a token's id, a subject (ending both) or all. The edge's watch reads tokens ended since its last look, and every 30 seconds reads the row of each token a request is using, so a long call or stream a revoked token authorised ends too. Signing a browser out ends only that session.

### MCP

**The official Go SDK, stateless, authorised by the edge alone.** `github.com/modelcontextprotocol/go-sdk` at v1.9.0 (the newest v1.x, 2026-11-17), imported only by `internal/mcp`. Its Streamable HTTP handler runs stateless with JSON answers: no `Mcp-Session-Id` is issued or read, and a server is built for each request, closed over the grant the edge put in that request's context, so no SDK session, and none of the SDK's own authorisation middleware, ever decides who a call acts for. Each tool's call is bound to that grant, so a revoked token ends a call in flight. `/mcp` takes only a token this edge minted for it: never a session cookie, never an issuer's token, and never a request whose `Origin` is another site's. The SDK's own DNS-rebinding check is off, because it refuses every request on a loopback listener whose `Host` is not loopback, which is every request through the same-host TLS proxy ADR-035 recommends; the edge's `Origin` check and bearer-only authentication stand in its place.

**The tools are the API's operations.** `list_workspaces`, `get_workspace`, `create_workspace`, `fork_workspace`, `suspend_workspace`, `resume_workspace` and `remove_workspace` call the same code the HTTP routes call, which decides who may do what. A refusal is the tool's error in billet's words, never a protocol error. The reads say they are read-only and removing says it is destructive. Tools that ride the relay (exec, sync, port-forward, screen) are rows of the same table once the edge serves their streams (#511, #1009, #1011).

### `billet ws`

**The owner's own command, an HTTP client of the edge.** `billet ws login` signs in through the code flow with PKCE on this machine's loopback, on a port of its own (RFC 8252), or with `--device`; it keeps the tokens in `$XDG_CONFIG_HOME/billet/ws.json` (else `~/.config/billet/ws.json`), the person's alone, and refuses a file others may read. `ls`, `show`, `new`, `fork`, `suspend`, `resume` and `rm` each record a request through the API, and `--wait` waits for the state it leads to. `attach` speaks the contract agreed with #511 and recorded there: `GET /api/v1/workspaces/{id}/attach` upgraded to a WebSocket (subprotocol `billet.attach.v1`), one relay frame per message, the window first; it reconnects after a relay reset, reads the workspace again after a move, refreshes once after its authorisation ended, and until #511 lands says the control plane does not offer attach yet. One WebSocket library (`github.com/coder/websocket`) behind one package, `internal/websocket`, serves both ends.

**Behind Cloudflare Access, the command carries Access's credential beside billet's, never instead of it.** Access decides who reaches the edge; billet still decides what they may do there. `--access cloudflared` asks `cloudflared access token -app=<server>` for the person's own token; `--access service-token` sends a service token's id and secret, read from the environment or a file only its owner may read, at every use, and never kept. A response that is Access's is said to be. A hosted assistant cannot carry an Access credential, so an operator who keeps the edge behind Access bypasses it for the routes a remote connector needs (below), or keeps `/mcp` out from behind it.

### A remote connector

A hosted assistant reaches `/mcp`, `/.well-known/oauth-protected-resource/mcp`, `/.well-known/oauth-authorization-server`, `/oauth/register`, `/oauth/token` and `/oauth/revoke` from its own cloud; `/oauth/authorize` and sign-in are reached by the person's browser. A self-hosted control plane that keeps its edge private exposes exactly those six routes through its proxy, or allowlists the assistant's published address ranges for them; everything else stays on its own network.

## Rejected

**Tokens bound to the browser session that approved them.** Signing a browser out, or a controller restart (which ends every GitHub session, ADR-036), would end every connector a person approved.

**A JWT access token.** A signed token is valid until it expires whatever the ledger says, so a revocation would wait out its life, and a key to sign it would be one more secret with a lifecycle. An opaque token read at every request is revoked at once.

**Registrations kept in the ledger.** An anonymous request would write a row, and a flood of them grow the ledger without bound, for nothing the consent page does not already protect.

**The device grant for every client.** It is the shape most phishing takes; billet's command line is the one client that needs it.

**A hand-written MCP server.** The protocol moves quickly (several revisions a year), and the SDK carries its negotiation, schemas and transport; confining it to one package and authorising every call by the edge's grant keeps what it may decide to nothing.

**An OAuth App, or GitHub's own tokens, for MCP clients.** A person would hand a third party a token reaching everything they can reach on GitHub; a billet token reaches their workspaces and nothing else.
