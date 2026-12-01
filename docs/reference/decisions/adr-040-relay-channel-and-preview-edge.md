# ADR-040: A relay channel the node dials, and a preview edge in front of it

Proposed, 2026-11-30. Issue #511, building [ADR-017](adr-017-workspaces.md)'s "Access". It is built in parts. The relay channel (wire 57) is built: a node dials it after registering, and the plane opens a job's terminal, a workspace's terminal and a workspace's preview port on it. The preview edge is built, over #976's per-workspace network. Attach over the edge is built: `billet ws attach` reaches a terminal in its owner's running workspace. The OAuth callback broker is built, and a workspace's guest is told its previews' URLs (wire 63). Every part below is built.

## Context

ADR-017 keeps every node outbound-only: nothing on a node or in a guest listens on a network, so no firewall is opened on any site. [ADR-032](adr-032-job-attach.md) reached a job's VM that way, with one command for each terminal. The node answered the command by dialling one connection back to the plane on a single-use token, bounded at eight per node.

That shape does not carry a preview. A page is dozens of requests, each a connection, and a command for each would put every one of them in the node's command queue, behind whatever launch or destroy is ahead of it. A workspace's terminal also needs the same reach, and so will the screens (#1010) and device port-forwards (#1009, #1011) that come later.

## Decision

### The relay channel (built)

**The node dials one channel, and the plane opens streams on it.**
- After each accepted registration at wire 57 or later, a node dials `POST /v1/nodes/{node}/channels/interactive` on its own identity, with `Upgrade: billet-channel`, and keeps it for as long as that registration stands. A node process holds one channel at a time: when it drops, every stream on it ends, and the node dials again after 1 s, backing off to 30 s while dials fail.
- The plane takes the connection and opens streams on it. No command is sent through the long-poll for any of them, and no connection is made per stream.
- The node never opens a stream. A registration proves who a node is, and only what the plane asks proves what the node may do; an open is that asking.

**What a stream reaches is named in its open, and the node reaches only what it holds.** An open names one of three kinds:
- **A job's terminal**, by the job's lease: the terminal server in the guest (ADR-032).
- **A workspace's terminal**, by its compute lease. It is reached only for a compute the ledger charges this node as a workspace, so a job's terminal is never reached under a workspace's kind.
- **A workspace's preview port**, by its compute lease and the port. It is reached only for a compute the ledger charges this node as a workspace, and only from inside the workspace's own network namespace (#510), whose rules refuse every port the workspace does not permit, whatever asks.

The vocabulary is closed. A kind the node does not know is refused by its own code, so a newer plane can ask and be told no. A new kind is a name and a node-side handler, and the channel does not change for it: an application's browser session over CDP (#1022) and a live view's screencast and input (#1026) are such kinds. Who may open one is the edge's question, not the channel's. The plane opens a stream only for a principal the edge authorised, whether by a person's session, an application's key or a single-session live-view token, and binds the stream to that grant.

**A refusal is billet's own words.** A node refuses an open with a code from a closed set and a fixed reason: `not_found`, `not_permitted`, `no_listener`, `not_running`, `unknown_kind`, `unavailable` or `busy`. The provider's error never crosses the channel, because it can carry a path or an address. The plane answers each code by a sentinel of its own and shows nothing of the reason the node wrote, since a faulty node could write anything there. It reads a code it does not know as could-not-tell, as it reads a workspace the node could not yet prove running.

**Neither end reads a stream.**
- The channel is a multiplexer of billet's own, `internal/relay/mux`. It frames, numbers and paces streams, and never decodes, logs or quotes what they carry.
- A terminal's frames are still ADR-032's, spoken only by the two ends.
- Each stream has a credit window in each direction, a wire constant: a side sends no more than its peer granted, and a grant allows the peer nothing until its frame holds the connection to be written (a peer that sends against it a moment early is not refused: #1044). The channel's one reader never writes; what it answers goes through a bounded queue, and a full queue ends the channel. So one person's stalled preview never stops the channel's reader or anyone else's terminal.
- A Firecracker guest's port is answered by its VMM: `OK` and a port is a stream, a close before any answer is nothing listening, and anything else is could-not-tell, never quoted. A stream given up while the VMM is asked stops the asking at once.
- A half-close reaches the far end as one, a Firecracker guest's terminal included, and a normal close still delivers what was written before it, within 30 s, and then lets the far end go. A failure resets the stream as lost, so a truncated answer never reads as a whole one. The node keeps a stream counted until its far end is let go. A normal close of a stream not yet established stops reaching its guest at once.
- Bounds: a channel carries at most 128 streams and answers at most 16 opens at once. A session holds at most one ping and one pong not yet written, and a stream at most one grant.
- The mux has no GOAWAY: nothing would send one, since a channel is replaced only once its node has let it go. Its frame type is reserved and refused.
- A channel that has been silent for more than 45 s (found within 60 s, at its 15 s pings), or whose writes have made no progress for that long, is ended, and the node dials again. Progress is counted a 4 KiB piece at a time, so a slow link that moves is never taken for one that stopped.

**One channel per process, fenced like new work.**
- The route is behind the wire's fence for new work, and the plane takes a channel only from the process registered now, at a wire with one, so a superseded process cannot dial one.
- The plane opens a stream only on the channel the node's registered process dialled, read under the book's lock on every pass of an open's wait and again after the certificate is asked about, and closes another process's channel when it finds it. A dial that passed the fence before a successor registered never displaces the successor's channel.
- The channel's certificate is asked about at every open, as the wire asks at every request, and every 30 s whatever is opened: one revoked since the channel was dialled, or past its NotAfter, is closed with every stream on it. A revocation list that cannot be read opens nothing and closes nothing.
- A job's terminal is reached only for an id shaped as a lease's that the ledger does not charge as a workspace's or a golden build's compute.
- A channel dialled again replaces the old one, which the plane closes with every stream on it. A node dials again only once its channel has ended, so the one replaced is either a connection cut on the way that the plane has not yet heard end, or a superseded process's, and no stream may go on through either. A successor's registration closes the superseded process's channel at once, on every path a registration takes, and returns only once it has closed, whoever began the close; a registration below the channel's wire closes the channel too, and an open waiting for a channel reads the registration again, so a successor below the channel's wire is answered as too old at once. The node numbers its own dials (`Billet-Channel-Dial`), and the plane never takes one no newer than a dial it has taken from that process. Only the node knows which dial it gave up on, so a dial stalled on the way, even one the plane first hears of after the retry, cannot replace the retry's channel with a connection the node has already let go. The newest number is kept on the node's record and goes with it. A person whose terminal was on a dropped channel reconnects.
- A channel ends with the registration it was taken under: the node expired or withdrawn, or a successor registered. The channel book reads registrations from a record of its own, never through the mutex a registration holds across a ledger write; the wire's shared fence, which a dial and a node's check of its workspace computes pass first, still does (#1041), and the newest dial number outlives the node being forgotten, so the same process registering again goes on from it.
- At wire 57 a job's terminal goes only by the channel; there is no fallback to the per-stream command of ADR-032, so a node whose compute cannot open streams answers that it has no channel. A per-stream command queued for a node below 57 can still be delivered to a successor at 57 (#1042).
- A stopping control plane cuts every connection still being upgraded and waits for its handler, closes every channel, waits for those being closed and for every certificate check in progress, an open's or the periodic one, which a channel's close ends, takes none after, and wakes every open waiting for one. A session's close returns only once every stream on it has ended. A hijacked connection outlives the server's shutdown, and the nodes dial whichever controller serves next.

**Classes are connections of their own.** The `interactive` class carries terminals and previews. A `bulk` class is reserved for streams of megabits each (#1010's screens), so that they never sit in front of a person's keystrokes or share a connection with commands.

**Compatibility.** The channel is reported, not refused, and nothing is added to any body older peers exchange:
- A node below 57 dials none. A job's terminal there still goes by `CommandAttach`, and a workspace's terminal or preview answers that it is not offered.
- An older plane answers the route with a bare 404, so a node dials only at the version it negotiated.

### The preview edge (built)

**Previews are served by the control plane's edge (ADR-035), on a domain of their own.**
- `server.edge.previews` names a domain that serves nothing but previews, and its wildcard certificate.
- The domain may not share the public origin's registrable domain, unless the domain is itself a public suffix. The public origin's host is compared in its ASCII form, as a browser compares it, and a host the bundled list cannot give a registrable domain is taken for the same site: what cannot be proved apart is refused. A single label is refused, since no browser separates sites by one.
- It belongs on the Public Suffix List, so that one workspace's origin cannot set cookies for another's. `billet check` says whether the bundled list has it, and whether the certificate names `*.<domain>` exactly; a certificate it cannot read is could-not-tell, never a mismatch.
- The edge serves the domain on its one listener and picks the certificate by SNI. **The domain is reserved whole**: a request whose `Host` or SNI is the domain or under it goes to the preview handler and never to the control plane's routes; a name under it that is no preview's answers 404, and a `Host` that differs from the SNI answers 421 in either direction. That handler is the only place the edge routes by `Host`; everywhere else `Host` still decides nothing.

**A preview's host carries its workspace's id and its port, never its name.** The host is `p<port>-<workspace id>.<domain>`. A workspace's name is free again after it is destroyed, and an origin must never be reassigned. Each port is an origin of its own.

**A preview session is handed off from a control-plane session.**
- **The redirect.** A browser navigating to a preview with no preview session is given a hand-off secret on the preview's host, in an `HttpOnly` cookie of its own that lasts two minutes and is named for that hand-off, so two tabs opening previews at once each keep theirs, and sent to the control plane's own origin with the secret's hash. Anything that is not a navigation (a request that is not a GET or HEAD, or one a browser marks with another `Sec-Fetch-Mode`) is refused, and begins no hand-off.
- **The check.** There, the session cookie's person is checked against the workspace: the owner, by GitHub's numeric id, on a grant that still sees the repository, and only on a port the workspace offers. Only the session cookie authorises it: a bearer token is refused, a person with no session is sent to sign in with GitHub and back, and an issuer's person is the owner by the GitHub account they linked (#969), never by their issuer's own subject. A session an issuer holds to an identity-aware proxy's assertion (#1077) previews nothing: a preview's own requests reach the preview's origin, which the proxy's token is not sent to, so its parent session is read without the assertion it is held to. A workspace the person may not preview is one that does not exist (404); one not running says so (409); a ledger that cannot answer is could-not-tell (503).
- **The ports.** A workspace offers the ports its recorded network names (#976's `workspaces.network.preview_ports`, the one authorising list) that `server.workspaces.network.preview_ports` still names, so a narrowed configuration ends a preview at once rather than at the workspace's next launch. A workspace recorded with no network, a record that does not read, and a deployment with no workspaces configured offer none: no ports is no preview, never every port.
- **The code.** The edge mints a single-use code that lasts a minute, bound to the hand-off secret's hash, and the browser redeems it on the preview's own host for a `__Host-` cookie there. A code is spent by any attempt, refused or not, and only that hand-off's cookie is cleared.
- **Who can see the code.** A code is redeemed by any browser holding the secret its proof names, and a guest's script can steer its owner's browser to the control plane with a proof of the guest's choosing, so the code must reach no script of the preview's while it is still good. **No service worker runs on a preview origin**: the edge refuses a request carrying `Service-Worker`, which a browser sends when it fetches a worker's script and every update of it, so none is ever installed to see a navigation's URL before the edge does; no billet before this one served previews, so none is left from an earlier version. Everywhere else a script could read the code (a frame's or a popup's location once a document commits there), it reads a spent one: **a code is spent by its first redemption attempt**, made by the navigation itself before any document at its URL commits, whether that attempt succeeds or is refused, a refusal for its `Origin` included. The control plane mints a code only for a top-level navigation (a browser's `Sec-Fetch-Mode` and `Sec-Fetch-Dest`, when it sends them, say a navigation to a document), so no frame a preview made in a browser that sends them is ever sent one (one that sends none is not told apart), and its answer is served `Cross-Origin-Opener-Policy: same-origin`, which takes a popup out of its opener's reach before it reaches the preview's origin. Together these cover a document something other than the edge commits there, a proxy's error page in front of it: no preview script can reach the window it is in. A proxy in front of the edge should still pass `/__billet/preview/session` through, and answer it with nothing of its own.
- **What it is bound to.** The preview session is held in the controller's memory only, like the person's GitHub token, and is bound to its parent session: every preview request reads the parent again, and an open stream is authorised again at every recheck interval while it runs, so signing out, a revocation, a narrowed grant or the parent's expiry ends it without a second request. A recheck that cannot tell ends the stream too, as it refuses a new request, and keeps the parent session for when it can.
- **Its basis.** It records the basis it was granted on (`owner`), so a later share list widens it without a new format.
- **What it can never reach.** A preview session cannot authorise anything on the control plane's origin, because its cookie never reaches it. A parent holds one preview session per preview host, opening it again replaces the last, and at most 32 hand-offs and 32 sessions at once; at most 64 hand-offs are authorised at once in all, at most 10,000 codes are held, and every one of these bounds is taken before anything is read.

**A preview is driven only from its own workspace.** A request carrying an `Origin` is served only when that origin is a preview of the same workspace, a WebSocket's, a hand-off's, a redemption's and the control plane's minting of a code included: another workspace's preview is a sibling on the same site when the domain is off the Public Suffix List, a host beside the domain on its registrable domain is same-site whatever the list says, and an opaque origin hides which it is, and each would carry the preview's `SameSite=Lax` cookie. A request with no `Origin`, a navigation or a client outside a browser, is the application's to judge.

**The edge strips billet's credentials, and passes the application's.** Before anything reaches the guest, the edge removes:
- billet's own cookies, the preview and hand-off cookies included, and the session's `X-Billet-CSRF` header;
- every `Authorization` header when any of them carries billet's credential: a billet token (`bat_…`, or a refresh token `brt_…`) under any scheme or none, or a bearer token from an issuer this control plane trusts, the scheme read in any case and ending at the first space or tab;
- the credentials a front end in front of the edge attaches: every header beginning `Cf-Access-` (Cloudflare Access's `Cf-Access-Jwt-Assertion`, `Cf-Access-Client-Id`, `Cf-Access-Client-Secret` and `Cf-Access-Token`), and its `CF_Authorization` and `CF_AppSession` cookies;
- every `X-Forwarded-` header and `Forwarded` a browser or a hop before wrote: the edge writes `X-Forwarded-For`, `X-Forwarded-Host` and `X-Forwarded-Proto` itself, the last the preview origin's scheme.

A later front end is added to that list deliberately. The application's own cookies and its own `Authorization` reach it unchanged, since an application's API authenticates with them. A response's `Set-Cookie` using one of billet's names is dropped, an informational response's included, and a cookie in a trailer is dropped whatever its name, announced or not; every response is sent `Cache-Control: private, no-store`, the edge's own answers on a preview origin included, and a guest's informational answers and trailers carry no `Cache-Control` of its own, since a preview is its owner's alone, and a guest's `CDN-Cache-Control`, `Cloudflare-CDN-Cache-Control`, `Surrogate-Control` and `X-Accel-Expires` are dropped, from its informational answers and trailers too, so no shared cache is told otherwise (a proxy in front of the edge should cache nothing on the preview domain regardless); a guest's headers are bounded at 64 KiB an answer, its eighth informational answer ends the request, and its answer must begin within five minutes; and a protocol switch to anything but the one ASCII token the request asked for is refused, its stream closed.

**A stream lasts as long as its authorisation and its assignment.**
- Every preview stream is opened under the preview session's grant and the workspace's binding to the compute it runs on, which is ADR-017's "assignment generation" here.
- A suspend, a resume onto another compute, a workspace that stops running or no longer lists the preview's own port, or a ledger read that fails or takes longer than ten seconds ends the stream: ADR-017's "an unknown result stops forwarding". The ten seconds are the edge's own clock, not the ledger's answer to a cancelled read, and an answer at or after them is discarded. A request that read the workspace while another bound the session installs nothing from that read: it reads again. Two preview sessions of one workspace are not ordered so: one that read the workspace before a move and installs its binding after the move ended the other's can dial the old compute until the next read, at most two seconds, and the node refuses a stream to a compute it no longer runs. A stale refusal (a workspace read as not running just as it resumed) is answered as read, and the person tries again.
- One failed read therefore ends every open stream, those bound while it ran included, and a person reconnects.
- Keep-alive connections belong to the preview session's binding, never to a request, so a pooled one dies with it. A binding nothing has used for five minutes is closed, and its workspace is no longer watched; the next request binds it again. An expired preview session is forgotten and what it opened ended, and one ended for good binds nothing again.
- A preview session runs at most 64 requests at once, and every preview together at most 512, taken before anything is read, so previews' long connections never take what sign-in and the API are served with; a binding holds at most 64 streams, each taking its place before it is dialled, refused at once when none is free, opening within 30 seconds (an open whose frame cannot be written to a stalled channel is bounded instead by the channel's own 45 seconds), and giving it back only once it is closed, since a dial outlives the request that asked for it and an upgraded connection leaves the transport's count. A preview's response is not bound by the edge's own read and write timeouts: its authorisation and its binding end it, and when either does, a write or read blocked on a browser that stopped reading is interrupted, a WebSocket's connection closed, and the interruption is over before the request returns.
- Every request a preview serves marks its workspace in use at most once a minute, beside the request, so idle warnings see a preview in use however its connections are reused.

**What an application learns of its own URLs** (built, wire 62).
- The control plane names each preview port's URL in the workspace's network, spelled by the one function the edge serves previews under (`config.EdgeConfig.PreviewOrigin`). A fork is told its own, since its id is its own.
- The node holds each URL to an http or https origin alone, on one of the workspace's preview ports, in printable ASCII with nothing a shell would expand. It refuses to start a workspace whose command names any other.
- The guest's metadata carries them under `previews`, one JSON string as `registry-mirrors` is.
- The node and the guest hold a URL to one expression (`provider.previewOriginGrammar`, written again in the agent): http or https, a host of ASCII letters, digits, dots and hyphens, and a port in range.
- At every start the guest agent writes them to `/run/billet/previews.json` (the list) and `/run/billet/previews.env` (`BILLET_PREVIEW_URL_<port>=<url>`), so an application can set its own redirect URLs and CORS origins.
  - It removes both files before its first read of the metadata, which may wait, whatever the guest turns out to run: a fork restored from another workspace's snapshot holds that workspace's files in `/run` until then.
  - It judges exactly one JSON value whole, and writes both files from that value: jq's status is its last value's. A list that is not ports and origins alone is written nowhere.
- A node below 63 ignores the field (reported, never refused), and its guest is told nothing.

**On a loopback edge**, which serves plain HTTP for a browser on the same machine, the preview, hand-off and session cookies are set without `Secure` and without the `__Host-` prefix, as every edge cookie is there; everything else above holds.

### Attach over the edge (built)

**Attach is a WebSocket on the public origin, and a preview can never open one.** `GET /api/v1/workspaces/{id}/attach`, upgraded with subprotocol `billet.attach.v1`, is served by the edge ahead of the API, behind the same authentication as `/api/v1`; `billet ws attach` (#517) is its client. The preview domain never reaches it, since a request there goes to `routePreview` and nothing else.

**Who may attach.** The owner alone, by GitHub's numeric id, on a grant that permits workspaces: a GitHub session cookie, or a bearer token billet minted for the API's resource. An MCP-resource token, an issuer's token and a person who is not the owner are refused, the last as a workspace that does not exist. `api.WorkspaceOps` decides it, as it decides every other workspace route. Then, before anything is opened, **the owner is proved again by GitHub's ids**, as a resume is (`Requests.ProveOwner`): a terminal is write access to the checkout, so a person who lost it since the workspace was created attaches to nothing. A workspace whose ids were never recorded, and a control plane with no workspaces App to ask, are refused.

**Everything that can refuse does so before the upgrade**, so a client reads a refusal as the API's JSON error. In order, the first four before anything about the caller is read:

| Check | Refused as |
|---|---|
| Not a GET | 405 `method_not_allowed` |
| A browser's `Origin` other than the public origin (none, as a command line sends, is accepted) | 403 `forbidden` |
| Not a handshake the library would take: HTTP/1.1, an upgrade to websocket, version 13, one well-formed key, no body, and the subprotocol exactly as written | 400 `bad_request` |
| Every person's terminals (128) at their bound | 503 `unavailable` |
| No grant | 401 |
| The person's own terminals (8, by GitHub's id, which a rename does not change) at their bound | 429 `unavailable` |
| Not the owner by GitHub's id | 404 `not_found` |
| The workspace not running | 409 `conflict` |
| No node wire served | 501 `not_offered` |
| GitHub says the owner may not write, or no workspaces App reaches the repository | 403 `forbidden` |
| GitHub could not be asked, or the ledger could not tell | 503 `unavailable` |
| No workspaces App at all | 501 `not_offered` |
| A node older than the relay channel, or a guest that serves no terminal | 501 `not_offered` |
| The node could not be reached, or did not open the terminal within 30 seconds (an open whose frame cannot be written to a stalled channel is bounded instead by the channel's own 45 seconds) | 503 `unavailable` |
| The workspace moved or stopped while the terminal opened, read again from the ledger within the open's bound once it has, or its binding ended at the handover (the source asked why within 30 seconds, whether or not it honours its context), or the grant ended meanwhile, which answers 401 whatever else did | 409, 503 for a ledger that could not tell (asked again within five seconds), or 401 |

**What it carries.** Each binary message carries exactly one ADR-032 frame of a kind the client may send: data, or a window's size of exactly its four bytes. A text message, a frame of another kind, or a message that is not exactly one frame closes the stream with 1003; one larger than a frame is closed by the library with 1009. Each frame the guest sends is one message. The edge reads at most a frame and its header a message; the command line reads a message as a stream, and needs no bound.

**How it ends**, each cause asked in this order when the stream ends, so one code says why:

| Cause | Close code |
|---|---|
| The guest's shell exited (its Exit frame was sent on) | 1000 |
| The edge is stopping, which ends every grant too | 1001 |
| The authorisation ended: sign-out, a revocation, a narrowed grant, a token's expiry, or a recheck that refused the owner or could not tell | 4401 |
| The workspace no longer runs where the stream reached it: suspended, resumed elsewhere, stopped, the ledger could not say, or a recheck found it not running | 4409 |
| A message that is not one frame a client sends | 1003 |
| The relay to the guest ended without an exit, a snapshot's restore included | 4502 |

The command line's reader sees 1000 and 1001 alike as the stream's end; only the first follows the guest's exit. It reads a 409 before the upgrade as it reads 4409 after it, since both say the workspace stopped running where it was read: it reads the workspace again, and joins it again or says it no longer runs. A close is sent within five seconds, after which the connection is closed under a client that did not answer it, and the edge, when it stops, drains its requests, then ends its own life, so each terminal is told so, and waits ten seconds of the terminals' own for them to close. The node's stream is closed after the shell's exit and aborted for every other cause: an abort is a reset as lost: the plane sends no data that was waiting for the connection when the stream was reset, and the node, the accepting side, discards what it had received and not yet delivered, so input queued for a guest whose terminal ended for its authority or its compute never reaches it. The plane's side still reads what the node sent before a reset, and a stream whose relay ended lets the guest's reader finish what arrived first, within half the close's bound (the other half is the close's own), before its cause is asked again, so a guest's Exit is never lost to one; the authorisation's end, the binding's, the edge's stopping or a refused recheck cuts that wait short. The rechecks run in the authority's life, not the relay's, so a refusal that lands while the last frames drain is heard. The guest's reader forwards nothing, an Exit included, once the authority, the binding or the edge has ended or a recheck refused. An Exit that arrives during the drain keeps the close's earlier bound. A write waiting for the connection is woken by its stream's end; a half-close waits behind data a Write already admitted. No node before this change opens a workspace terminal (none sets `guest-attach` for a workspace, measured against v0.53.0), so the abort means this wherever a terminal opens. An Exit is delivered before the close that follows it, and its write and the close share one five-second bound, so a client that stopped reading holds nothing past it. A controller whose scheduler fails stops its node wire before its edge, so its terminals end as the relay lost (4502), which the command line joins again once a controller serves. A close's reason is billet's words, never the guest's. The stream is bound to the workspace's compute by the same binding the previews are (`edgePreviews.Bind`, with no port), so a suspend or a move ends it as it ends a preview.

**Asked again while it is open.** At every `authorization_recheck` (5 minutes), within 30 seconds: a session's own recheck, which asks GitHub whether the person's sign-in still stands, then the API's decision and GitHub's proof again. Each recheck also marks the workspace in use, as a preview's request does, so idle warnings see a terminal. That is about three calls to GitHub a terminal every five minutes, which at the bound of 128 is within an installation's hourly limit with room for everything else.

**A command line's terminal lasts at most its access token's hour.** A token's grant ends at its expiry, and the terminal with it (4401, which ends the shell the guest ran for it); the command line refreshes its token and attaches again, a new shell in the same checkout, and a session in which the guest spoke earns its reconnects again; one closed before the guest said anything does not. A session cookie's terminal lasts as long as the session, and one admitted through an identity-aware proxy's token no longer than that token (4401 at its expiry, as any request it admitted ends then).

**The guest's terminal.** A workspace's guest starts the terminal server once its deliveries are received and its checkout mounted, when its metadata asks with `guest-attach`, which a workspace's always does: the same `billet guest attach-serve` a job's guest runs, as the workspace's user, starting in its checkout. It never starts before a golden's capture, since a golden's build is no workspace. A guest from before this answers that nothing listens, which is answered as not offered.

The library is `github.com/coder/websocket`, behind one package, `internal/websocket`, which the edge and the command line share.

### The OAuth callback broker (built)

**An application's OAuth provider redirects to a fixed callback on the edge.**
- The callback is `<public origin>/previews/oauth/callback`, registered with the provider once for every workspace.
- **The start.** The application sends the browser to `/__billet/oauth/start?to=<the provider's authorisation URL>&callback=<a path>` on its preview host, with its preview session.
  - It must be a navigation, and from the preview itself: where the browser sends `Sec-Fetch-Site`, anything but `same-origin` is refused, since a navigation from another site, or another workspace's preview, carries the preview's Lax cookie. A browser that sends no Fetch Metadata is not held to this.
  - `to` must be an absolute https URL with no user and no fragment, its host in ASCII (a browser maps another script, or a fullwidth letter, to ASCII before it resolves it), off the control plane's origin and the preview domain. The origin is compared by host and by port as a number, so `:0443` is port 443. A host a browser reads as an address (its last label a number) counts only as the dotted quad a browser writes: `127.1`, `0x7f.0.0.1` and `2130706433` are refused as the edge's own. Its one `redirect_uri` must be the broker's callback, exactly. It may name at most one `state`, and no `response_mode` but `query` (an empty one included): a form post carries no session cookie across sites.
  - `callback` must be a path on the preview as a browser sends it: no query, nothing encoded, no dot segment, and nothing under `/__billet/`.
  - The edge replaces the application's `state` with a ticket, one-use and held by its hash for ten minutes. The ticket is bound to the parent session, the workspace, the compute the preview is bound to now, the preview host, the callback path, and the application's own `state`.
  - A session holds at most 32 tickets, and the control plane 10,000.
- **The return.** On the callback, every ticket the answer names is spent before anything is judged. The fields are read one by one from the raw query, so an answer the query parser refuses whole still spends its ticket. The session cookie must be the ticket's, by its hash, and still stand (rechecked). The owner must still be authorised for the preview, and the workspace must still run on the same compute.
- **The forward.** Only then does the browser go to `<the preview's origin><callback>`, with the provider's parameters and the application's own `state`, or none when it sent none.
- **The forward goes to the workspace's preview, not to a compute.** The callback proves the workspace runs on the compute the ticket named. The browser then follows its redirect to the preview, which serves whichever compute the workspace runs on at that moment. A move between the two (milliseconds) delivers the answer to the same owner's same workspace on its new compute, which is the preview's own rule.
- Every refusal forwards nothing and quotes nothing the provider sent. A session that could not be checked answers 503, not that it ended. A refusal for a missing session never sends the browser to sign in, which would carry the provider's code along. Both ends answer with `Referrer-Policy: no-referrer`.

**The edge's own authorisation server sends no code to itself or a preview.** Dynamic registration accepts any https redirect. A client id carries its registration, so one can be made by hand. Without this refusal, a guest could send its owner's browser through the edge's consent with the broker's callback as the redirect and a ticket as `state`, and receive a billet code. So a redirect to the control plane's own origin (host and port) or into the preview domain is refused at registration, and again at authorize. A loopback client on another port is not the control plane.

### What revises #28's listener rule

Three of ADR-017's five public endpoints are described here: the preview edge, attach and the OAuth callback broker. With ADR-035's sign-in and API, they are served on the one edge listener the controller serves. MCP is #517's.

## Rejected

**A command for each preview connection.** It puts a person's every click in the node's command queue, behind launches and destroys, and the queue's ten-minute bound becomes a page's.

**HTTP/2 or an existing multiplexer between the node and the plane.** Only the node can dial, so the plane must open streams on a connection it did not make: an HTTP/2 server cannot open a request toward its client. A multiplexer module would be a dependency for what billet holds in one small package, under its own tests and fuzzing.

**Forwarding a node's port to the plane.** It is a listener in all but name, and it reaches whatever the port reaches rather than one named instance.

**A preview's host carrying the workspace's name.** A name is given again after a destroy, and a reused origin carries a browser's cookies, storage and service workers into the next workspace.

**Preview sessions in the ledger.** The parent session's GitHub token is in memory only, so a restart already asks the person to sign in again. A preview session at rest would add a secret to the ledger and keep nothing.

## Consequences

- A node holds one more connection to its controller. A channel keeps its permit on the wire's operational connection budget for its whole life, so the budget is 1024 rather than 512, which holds ADR-023's 256 hosts with room.
- A controller restart ends every terminal and preview stream, and the nodes dial the next controller within seconds. A person reconnects; nothing the workspace runs is touched.
- Previews and workspace attach work only where a backend runs workspaces. The whole chain, from sign-in at the edge through the hand-off and the node's relay channel to a guest's port, a suspend and a revocation ending an open stream, is proved end to end on billet's simulated backend; Firecracker's half (the namespace dial, #510) is measured on its own, and a real Firecracker workspace served through the edge is not yet.

## Amendment, 2026-12-01: applications' keys

An application's key (`bak_…`, [ADR-044](adr-044-applications.md), #1025) is billet's credential too, and is stripped with the others: every `Authorization` header is deleted when any of them carries one, under any scheme or none.
