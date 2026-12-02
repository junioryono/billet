# ADR-046: Browser contexts: an application's saved browser state, sealed on the control plane, one writer at a time

Accepted, 2026-12-02. Issue #1023, building on [ADR-042](adr-042-browser-engine.md) (the browser engine and its profile pack), [ADR-044](adr-044-applications.md) (applications, their keys and quotas) and [ADR-039](adr-039-sealing.md) (sealing). Built: contexts and their versions in the ledger (migration 102), the profile's save and load over the node wire (wire 68), the streamed seal, the context store (`internal/contextstore`), the controller's save before stop and push before start, the sweep of objects nothing needs, and the API's context routes. The measurements are in [the browser contexts record](../records/browser-contexts.md).

## Context

An application's browser session (#1022) is a fork of a browser golden, started from a fresh profile and destroyed after its run. An application whose end user signs in to a site through a session's live view wants that sign-in in the next session, which runs on another fork, perhaps on another host, perhaps days later. What carries it is the browser's profile: its cookies, its storage and what else Chrome keeps, which the engine packs by allowlist and restores (ADR-042). A profile is a credential of the end user's: whoever holds it is signed in as them.

So a profile has to outlive the VM that made it, be kept where no node and no reader of the store can use it, reach only a session of the application that owns it, and never be written by two sessions at once, since two browsers saving one sign-in each overwrite the other's.

## Decision

### A context is the application's, keyed by its own id

**A context is a row of its application's, named by an external id the application chooses.** One standing context of an application has a given external id: a second creation answers `409 context_exists` naming the first, so a caller that lost its answer finds what it made. A context is admitted against the application's `contexts` quota (ADR-044) in the transaction that records it. Every route is an application's key's, carrying `browser:contexts`, and another application's context is answered as one that does not exist, as another's session is, refused in the ledger before anything else of it is read. A session that starts from a context restores its saved state into a browser its key drives, and one that persists writes it, so its start needs `browser:contexts` beside `browser:sessions`, and so does CDP to it, the mint of a live view of it, and the release of one that persists, each beside its own scope: a key that does not carry `browser:contexts` reads and writes no one's sign-in, by starting a session, driving one another key started, or handing out its view.

**What the API answers of a context is its status, its identity and when its ready version was saved, never its contents.** Nothing of a profile leaves the control plane but to the node that restores it.

### A version is ready only once it is read back

**A context's state is a list of versions, and exactly one may be ready.** A persisting session's save makes a `saving` version; the controller pulls the profile from the node, seals it, writes it to the store, reads it back, opens it and compares its size and SHA-256 with what the node said it saved, and only then marks it `ready`, in a transaction that also supersedes the previous ready version and refuses if the context was deleted or its data key changed meanwhile. A save that fails, or runs past `save_timeout`, is `failed`, and the context keeps the ready version it had. A write the store acknowledged is not a version: an object store's acknowledgement is not a proof the object reads back whole, and an end user's sign-in silently lost on the next session is the failure this rule prevents.

**The save happens before the VMM is stopped, and is bounded.** A persisting session's release asks its node to stop the browser with a save, then pulls the pack, then stops the VMM. The bound is `save_timeout` from the release; past it the version fails, the session is released without it (`save_lost`, durably, so no later pass or successor controller begins a save it was told it lost), and the VMM is stopped all the same: a save never holds a session's capacity. The bound travels on the wire and the node subtracts what it waited, so a node never works past it.

### The control plane holds every key and every store credential

**A node never holds a context's key or a store's credential.** The node packs the profile into a spool file of its own, and the plane pulls it over a stream of the relay channel the node already dials (a new kind, `browser-profile`, on the bulk channel so it never sits in front of a keystroke). The plane seals it under the context's own data key, in authenticated segments (a stream of AES-256-GCM segments under a key derived per stream, each bound to its place, index and whether it is last, after the STREAM construction; `upstream-references.md` names the prior art), and writes the sealed object to the store. A start pushes the opened pack the other way; the node verifies its size and SHA-256 before the engine restores it. A node that is compromised sees the profiles of the sessions it runs, which it would see anyway in their guests, and nothing else.

**The alternative, sealing on the node, was refused.** It would put a key that opens every version of a context on every node that ever ran a session of it, and a store credential that can read every context's object on every node.

### One writer at a time

**A context's writer is its open persisting session, and there is no other lock.** A persisting start is decided in the transaction that records it: while the writer runs, `409 context_locked`; once its release is asked and its save is in flight, `409 context_not_ready` with a `Retry-After` of the save's remaining time, from 1 to 30 seconds; with no writer, the start becomes the writer. The writer stops being one only when its session ends on its compute's proof, or when its save is lost, so a crashed controller or a node that went silent never leaves two writers. A start that does not persist is never refused for a writer: it runs from the ready version beside it.

### The identity is pinned and moves forward only

**A context is pinned to the whole identity its first ready version was saved with, on that golden and that Chrome.** A site that saw one browser sign in and another come back with its cookie may end the sign-in, so every session of a context sends its pinned identity whole and learns nothing new, on the pinned golden while it is published. Once it is not, the next persisting session runs on the newest browser golden, sending the chosen fields and learning the guest's own, and its ready save moves the pin forward, never to a golden whose Chrome is older than the pin's, since Chrome does not promise to read a profile a newer version of itself wrote. A session that does not persist meanwhile runs the same way and moves nothing. A pinned golden still published that the configuration no longer offers starts no session of its context until it is retired or offered again: moving off a published pin is what the pin forbids, so the start answers that no golden is offered, never that the request was wrong.

### Deletion destroys the key

**A context's deletion destroys its data key in the transaction that marks it deleted.** From then on no copy of its objects opens, wherever it was copied to, whatever the store keeps. The objects are removed afterwards by the controller's sweep, which also removes superseded and failed versions once no open session started from them. A deletion is refused `409 context_locked` while a writer holds the context, so a save never lands in a context deleted under it, and the ready commit refuses one anyway. An application's removal deletes its contexts and destroys their keys in its own transaction (ADR-044).

### Where contexts are kept

**`server.browsers.contexts.store` is an S3 bucket or a directory on the control plane's host, through billet's own clients.** The bucket is reached through billet's signer, its refusals read as `internal/awss3` reads them, and an object is gone only on S3's 204 to a delete or `NoSuchKey`; a directory installs each object through billet's one durable ordering and is gone only on ENOENT. A directory is refused with a PostgreSQL ledger, whose standby may be another host. Only `internal/app` builds a store (depguard's `contextstoreconsumers`).

## Consequences

- A session of a context is placed only on a node at wire 68, and a start of one waits for its push before its engine starts: a larger profile is a slower start, measured in the record.
- A profile is at most the engine's pack bound, 256 MiB.
- An operator who stops offering a golden image or shape while contexts are pinned to it stops their sessions until that golden is retired.
- `egress_pool` is recorded and does nothing until #1027; `stealth` is refused until #1033.
- An operator's commands for contexts (listing, deleting one, reading a version's record) are not built ([#1189](https://github.com/billet-dev/billet/issues/1189)); the API is the only way to them.

## Not done

- No context is shared between applications, and none is copied: a fork of a context is a new context an application saves to.
- A version's history is not kept for rollback: a superseded version is removed once nothing reads it.
