# ADR-047: Browser sessions: an application's browser as a workspace compute, released only on proof, reached through the edge

Accepted, 2026-12-02. Issue #1022, building on [ADR-017](adr-017-workspaces.md) (workspaces, goldens and their compute lease kind), [ADR-042](adr-042-browser-engine.md) (the browser engine in a guest), [ADR-040](adr-040-relay-channel-and-preview-edge.md) (the relay channel and its streams) and [ADR-044](adr-044-applications.md) (applications, their keys and quotas). Built: the node's half (wire 66, the browser launch, the three stream kinds), the control plane's half (migration 101, `internal/browser`, `internal/browserctl`, `server.browsers`), the API and CDP through the edge, and the live view's token and route (migration 105). The measurements are in [the browser sessions record](../records/browser-sessions.md).

## Context

An application (ADR-044) wants short browser runs for its end users on billet's hardware: a browser it drives over CDP, from its own backend, and that an end user may watch and type into. billet already restores a Firecracker fork from a golden in a network namespace of its own (in about five seconds to a released fork on the reference node, under load), proved unique before anything reaches it (ADR-017, #938), and #1021 put a browser engine in the guest that starts Chrome from an identity and serves CDP, a screencast and one holder's input on vsock ports (ADR-042). What was missing is the unit of capacity a session is, who may release it and when, how a session's browser is reached from outside, and what an end user is handed to watch it.

## Decision

### A session is a workspace compute, of its own kind

**A browser session's VMM is a row of `workspace_computes` of kind `browser_session`, never a lease.** A lease is a GitHub job's, with a runner and a scale set behind it; a session has neither. A workspace compute already has what a session needs: a placement charged against the host until its VMM is proved gone, a node that never sweeps it or adopts it as a job, and every capacity sum reading it beside leases, held by a structural test. A third kind inherited all of that, so a session cannot be double-booked or released early by any path the workspaces' rules already close. The session itself is a row of `browser_sessions`, beside its compute, recording its application, its state, what its start sent and what its engine verified.

**A session is admitted against its application's quotas in the transaction that records it.** Its concurrent sessions and the sessions it started in the trailing minute are counted where the session is written, so two requests at once never both take the last place (ADR-044's rule, applied here).

### Time only asks

**An idle timeout, a lifetime and a start that took too long each record a release request; none destroys anything.** The controller (`internal/browserctl`) carries out a release by asking the node to destroy the VMM, and the session's compute leaves its charge only on the node's proof the VMM is gone, the host's positive absence twice across a grace, or a named operator's assertion for a host they decommissioned, exactly as a workspace's does; a session released before its start was handed to a node needs none. A timer that destroyed would release capacity for a VM still running on a node that did not answer. A session whose application was removed is asked to release the same way, and a key's revocation ends the key's streams, never the VM.

**Activity is what a person or a program does through billet.** A CDP stream open, a CDP stream in use (recorded every ten seconds), and a live view open each move the session's last activity forward. A session its request marks `interactive` takes an idle timeout of its own, longer by default (`interactive_idle_timeout`), since a live view's viewer may send nothing for longer than a program driving CDP does; a request may still name a shorter one. An open CDP connection is activity at each recheck while the session runs, whether or not anything is sent on it.

### A session is ephemeral, and a context is the seam

**A session that names no context starts from a fresh profile, on a fork, and its profile does not outlive its VM.** The ledger keeps the session's record (its identity, its times and why it was released) for its application to read. Keeping an application's saved browser state across sessions, which holds whatever its sites left in the browser, needed sealing, a store and one writer at a time; that is browser contexts, [ADR-046](adr-046-browser-contexts.md) (#1023), built after this. A session names its context, or none, and the start and the release are where a context's push and save hook in.

### What a session's browser says it is

**An ephemeral session's start learns the guest's own fields.** The application chooses what a site may ask of a browser that is the application's to choose (locale, languages, timezone, screen and window); what is the guest's own is learned from the guest itself, never emulated (Chrome's build and user agent from Chrome's own answer, the CPUs, the device memory and the WebGL renderer from a page the engine verifies, and the fonts from a digest of the fonts installed), and answered back as what the guest reported, labelled as the guest's wherever it is shown. The start request carries `learn` explicitly, so a context's pinned start, which sends a whole identity and learns nothing, can never become a learn by a field left out.

### Its network

**A session's egress is open, in a namespace of its own.** A session reaches whatever site its application sends it to, so a list of destinations is not offered yet: a node refuses a session's command that names one, rather than carry a policy it was not built to enforce. The host's forward chain around every workspace namespace drops the IPv4 ranges no workspace opens a connection into (private, shared and link-local) either way, and IPv6 never leaves it; its resolver answers are observed where the node can ([ADR-028](adr-028-host-enforced-egress.md)), and its connections are not tracked destination by destination, as a job's are. Nothing reaches the guest's engine before the fork is proved unique and released, and egress is held until that proof (#1070).

**Amended 2026-12-04 (#1469): a session's egress is a full workspace's.** A session ran open, so its own chain refused nothing: only the host's rules around every workspace dropped what it sent its host's networks, silently, and nothing applied the operator's deny list. A session now runs as a full workspace does ([ADR-028](adr-028-host-enforced-egress.md)): every public destination as a listed policy, its own chain refusing the internal ranges, the networks its host is on, the node's own public addresses and `server.workspaces.network.egress.deny`, resetting and recording each, rewritten at every sweep and closed when its rules cannot be proved. Its start names that network (wire 90), and every new session is placed and started only on a node at it; a node at it runs a start an older plane said open the same way, with no deny list, and never starts one open; a fork it finds running open (an older node process's, its start asked again) is ended and restored afresh. A session an older node process started and recorded running stays open until it is released. A list of destinations is still not offered.

### Reached through the edge, never the node

**An application reaches its session's CDP at the edge, with its key, and the edge carries nothing of the request to the guest but the WebSocket's key.** The node dials the control plane for the relay and serves no listener an application reaches (ADR-040), so the edge opens a stream of the relay channel to the session's node, which dials the engine's CDP port on the guest's vsock. The edge answers the client with its own 101, only once the engine's own answer passed strict checks, and every end of the stream resets the relay as lost, so input still buffered at the node when the reset arrives is dropped rather than delivered.

### A live view is handed out as a token

**An end user watches a session through a live view the application mints, a token bound to one session and one mode, kept as a hash.** An application must not hand its key to an end user's browser, and an end user's page cannot hold a session of the edge's. So the application mints a short-lived token (`blv_`, 256 bits, its SHA-256 alone in the ledger, at most an hour to open) for one session and one mode: `view` watches, `input` also types. The token travels in the WebSocket's subprotocols, never a URL a log or a referrer would keep, and it is the request's only credential: a request carrying an Authorization header is refused, and any origin is accepted because nothing about the request is ambient. The view ends with its token's revocation, its minting key's revocation or expiry, its session's end, or the edge's stop, and the close code the edge chooses says what it saw, not why: `4401` when the token or its key no longer stood (which of them is not said, and a session's end, which deletes its tokens, may be seen this way first), `4409` when the session stopped running or could not be read again and again, `1001` when the edge stopped, `4502` when a frame could not be carried either way (which side failed is not said), and `1000` otherwise, the engine ending the view between frames or a viewer's frame refused among it (a viewer's message past the WebSocket's own limit is closed `1009` by the library before the edge chooses); a client reads the session again before it concludes anything. A token's expiry bounds only its opening, so an already-open view is never cut off by it.

**The edge terminates the view's WebSocket and reads its frames, unlike CDP's.** A frame is a kind byte, a length and a payload; the edge carries each engine frame as one message, copied through as it is read, and a viewer's frame only for an `input` token. The edge has to read them to hold a view-only token to watching, which the engine's two ports already separate, and to bound a frame the engine stalls in. What a person sees and how an application embeds it is #1026's.

## Alternatives refused

**A session as a lease.** Leases are GitHub jobs: a runner registration, a scale set, a job's history and reruns. Every one of those would have needed a "not a job" exception, and a missed one would have been a session reaped as a lost job.

**A timeout that destroys.** Simpler, and wrong for the same reason it is wrong for a job: a node that did not answer may still be running the VM, and capacity released for it is capacity sold twice.

**A live view on the application's key, or a URL carrying a token.** The first gives an end user's browser a credential that starts sessions; the second puts a bearer token in logs, history and referrers.

**Reaching the node directly.** A node dials the control plane for the relay and serves no browser listener of its own, by design (ADR-040); a listener on every node, reachable by end users' browsers, would be a second edge with none of the first's checks.

## Consequences

A session's start is serialized on its node's command loop with every other workspace command, so a node starts at most about one session every seven to ten seconds on the reference node (#1132). The live view's relay write and a frame's final flush are not interrupted by a reset once the shared connection holds them (#1248). Prior art is cited in [the upstream references](../upstream-references.md#prior-art-and-references-for-the-browser-engine-read-and-not-copied): Steel's and Browserbase's sessions, contexts and live views were read and nothing of either is in billet.
