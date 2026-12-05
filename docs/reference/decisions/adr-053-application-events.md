# ADR-053: An application's events are told in the transaction of their change, and sent to its webhook signed

Accepted, 2026-12-04. Issue #1028, building on [ADR-044](adr-044-applications.md) (an application and its keys), [ADR-046](adr-046-browser-contexts.md) (contexts), [ADR-047](adr-047-browser-sessions.md) (sessions and the live view) and #1024 (sealing). Built: the closed set of events, the per-application stream and its pull route, the webhook an operator sets, its sealed address and secret, the signed delivery, its bounded retries and its report, and the retention of both.

## Context

An application learns what happened to its browser sessions and contexts by asking: it polls each session to learn whether it started, ended or failed, and has no way at all to learn that a persisting session lost its save or that someone opened a live view. The reference deployment, which keeps its end users' signed-in state in contexts and hands them a live view to sign in again, needs to hear of a failed session, a lost save and an opened view within seconds, and of a context that needs its user to sign in again (#1032) most of all, without holding a CDP connection to every session.

Two kinds of application read events: one with an endpoint the control plane can reach, which wants them pushed, and one with none (a backend behind a NAT, a batch job), which wants to read them in order from where it left off.

## Decision

### An event is written in the transaction of the change it tells

**The ledger's writer tells an event exactly where it records the change**, through one helper (`alloc.appendEventTx`), so an event exists if and only if its change committed: a session's start where `MarkBrowserStarted` records it; its end or failure where its compute's proof ends it; an idle timeout where its release is recorded with that reason; a context's save where its version is made READY; a lost save where a session that ran stops persisting; a deletion where it is recorded; a live view's open where the edge records it, once its viewer is upgraded. Each call site raises its event once a change: a release asked again records nothing, a session ends once, a version leaves saving once, and a save is lost once because the session's persisting ends once. A session that never ran is told no lost save, since it had no profile to lose.

**A live view's open is told once the view is open, and never for one the edge refused.** The view's last admission (`AdmitBrowserView`) is one read of its token, session and key, judged by the allocator's clock, and writes nothing. The edge refuses after it too (the grant revoked meanwhile, the token's or the admission's time passed, the session stopped, the upgrade failed), so the open is recorded only once the viewer's connection is upgraded, by the stream's `Opened` (`MarkBrowserViewOpened`), in a transaction of its own that tells the event; a view whose open could not be recorded is ended as a relay lost, and its viewer connects again. A token's first open tells exactly one event: its row records it (`browser_live_views.opened_at`), so a viewer reopening with the same token tells nothing more.

**The types are a closed set** (`internal/appevent`): `session.started`, `session.ended`, `session.failed`, `session.idle_timeout`, `context.saved`, `context.save_failed`, `context.deleted`, `context.needs_sign_in` (reserved for #1032, which emits it through the same helper), `live_view.opened` and `webhook.test`. The log keeps the type as text closed in Go, so a type added later needs no migration.

**Nothing a guest or a site wrote reaches an event.** An event's data is a struct of ids, words of billet's closed vocabularies, the application's own external id and billet's times. It has no field a session's detail, its browser's product, a guest's report, a Chrome build or a version's failure reason could be put in, and a field outside its shape (an id that is not billet's, a word that is not one) is left out of the rendering rather than refused, so an event never holds back the change it tells. A session's failure is told by its state; why it failed is the session's record, read through the API, labelled as it is.

### One stream an application, numbered where it commits

**Each application's events are numbered from 1 in the order they commit**, by a counter on the application's row (`applications.event_seq`, migration 121) that each event's transaction takes. The single writer orders those transactions, so the numbers are the commit order. The counter lives on the application's row, which is never deleted, rather than being read from the log, which is pruned: a quiet week would otherwise empty the log, start the count again at 1, and leave a reader holding a later place reading nothing. One counter an application, so a place says nothing of another application's events.

**An event is rendered once**, in its transaction, as the one body its webhook is sent and its pull stream answers: the Standard Webhooks payload's shape (`type`, `timestamp`, `data`) beside billet's `id`, `application_id` and `seq`. The JSON is a contract with every receiver: a field is added, never renamed.

**The pull stream** is `GET /api/v1/events?after=<seq>&limit=` with `events:read`, which ADR-044 reserved. It answers the application's events after a place, in order, and `next`, the last event's place, or its own place when it held none, so a reader asks again with it and misses nothing. An event's body that does not read as billet wrote it (not one JSON object, another application's, another place's or another row's, an id or a type outside its shape) ends the page before it: the events before it are answered, with `next` at the last of them, and a page that would begin with it is could-not-tell (503), so the stream is never answered past it and never with a partial event. A field or a type this billet does not know is answered as it reads rather than refused, so an older billet serving the stream after a rollback answers what it can rather than holding the stream at that event until its retention.

### The operator sets the webhook, and it is sealed

**An application's webhook is its operator's to set** (`billet applications webhook set <app>`), as registering the application is (ADR-044). An application setting its own address through the API would have the control plane send a request to whatever address a key names, the control plane's own network included (an instance metadata address, a service bound to a private address); an operator is trusted with where the control plane's requests go, and a key is not.

**The address is a credential, as an alert destination's is** (#537): an endpoint may authenticate by its URL. It is read from a file only its owner reads or from standard input, never an argument, held to `alerts.ParseURL` (https, or plain http to a literal loopback address), and nothing billet writes quotes it, its host included. The signing secret is `whsec_` and 32 random bytes, which billet draws and prints once on stdout.

**Both are kept sealed in the ledger** (`application_webhooks`), under the application's own data key in a domain of their own (`application-webhooks`), each value bound to the application, its field and the webhook's version, so a value never opens for another application, as another field, or from a version put back. The data key is recorded only in a transaction that reads the application standing (`RecordApplicationWebhookDataKey`, as a context's is recorded only while it stands), and the sealed row only at the version it was prepared from and under that data key, so a removal racing a set never leaves a webhook or a data key behind. Removing the webhook or the application destroys the data key in the transaction that records it.

**A rotation keeps both secrets for a day.** `rotate-secret` seals a new secret beside the old one, which signs each delivery too until `WebhookRotationGrace` (24 hours) passes, so a receiver moves to the new secret without missing a delivery.

### A delivery is signed, bounded, retried and then reported

**Each event of an application that has a webhook is owed a delivery**, a row written beside the event in the same transaction. The controller's loop (`app.webhookDeliverer`) carries it out afterwards, so a destination that hangs or refuses holds no transaction, no session and no ledger write: a session's change waits on nothing a webhook does.

**A delivery is signed as the Standard Webhooks specification describes** (https://www.standardwebhooks.com, read 2026-12-04): `webhook-id` is the event's id, the same on every try, by which a receiver deduplicates a delivery made twice; `webhook-timestamp` is the send's time in seconds; `webhook-signature` is `v1,` and the base64 of an HMAC-SHA256, under the secret's bytes, of the id, the timestamp and the body joined by full stops, one for each secret that signs. Receivers verify it with the specification's own libraries; billet's signature reproduces the specification's published example exactly (`TestASignatureIsTheSpecificationsOwn`).

**It is sent through the alerts' sender** (`alerts.Sender.SendWith`): its own HTTP client, bounded at ten seconds a try, refusing a redirect rather than following it to an address the operator never named, keeping no idle connection, never reading the destination's answer past its status, and building every error from the class of the failure alone, so neither the address nor anything the destination wrote reaches a record or a log. A caller's header may not replace a field the sender writes itself.

**One request in flight an application, and no application waits for another.** Every five seconds the loop lists the applications owed a delivery now, the one owed longest first, and starts a turn for each that has none under way, at most sixteen at once, without waiting for any: a turn that hangs holds its own application's place and nothing else, and the next look starts the others' turns beside it. A turn sends what is due twenty at a time, page after page, for at most thirty seconds. Before each send the turn asks the ledger that the delivery is still owed to the webhook it opened, by its version and data key, so a webhook removed or replaced in the middle of a turn is sent nothing more of it; the one send already under way may still reach it, which no ledger write can hold back, and its answer is recorded only while that webhook stands (`SettleApplicationWebhookDelivery` and `RetryApplicationWebhookDeliveries` are fenced on its version and data key), so a delivery the old address took, or refused, is owed to the webhook that stands still. **A failed try is the destination's, not one event's**: it ends its application's turn and is counted against every delivery its webhook is owed then, each moved to the same wait, so a destination that does not answer is asked once a try rather than once an event, holds no healthier application's place at the next look, and its backlog is given up on together after its tries rather than one event's tries after another. A 2xx delivers; a 4xx other than 429, and a redirect, are given up on at once, since no try can change them; anything else is tried again after 30 seconds, doubled after each try up to an hour, ten tries in all, about three hours (`TestTheRetryScheduleIsAboutThreeHours`), and then given up on. A webhook that cannot be opened (its data key gone, a value its key, its data key or its place refuses) counts as a failed try of what it is owed, so it is reported after its tries rather than owed for ever, and one opened again is delivered; a key-management service or a ledger that did not answer counts as nothing, and the next look reads it again. A delivery whose webhook or event is gone is given up on at once, counting no try. A webhook set over another takes what the other was owed, sent to its own address and signed with its own secret; a removal gives up on it. A delivery sent and not recorded is sent again, which the receiver's deduplication absorbs.

**What was given up on is reported, never silent**: in `billet applications webhook show <app>` (its recent failures, by event, type, tries and billet's own words for why), in `GET /api/v1/application`'s `webhook` member for a key that reads its events (pending, failed, the last failure and when), in the control plane's log, and as `billet_application_webhook_deliveries{state}`.

**Events and settled deliveries are kept a week**, then forgotten by the controller's hourly retention, which runs whether or not an edge is served; an event whose delivery is still owed is kept until it settles.

## Rejected

**An application setting its own webhook through the API.** The SSRF above. Revisited if an operator's allowlist of destinations becomes something billet can prove.

**The event's number read from the log (`MAX(seq) + 1`).** The log is pruned, and the number would start again once it emptied.

**Holding an application's later deliveries behind an earlier one awaiting its retry**, for a strict order. One event a receiver cannot take (a payload it rejects with a 500) would then hold every later one for three hours; each event carries its place, by which a receiver orders what it is sent.

**A signature of billet's own design.** The specification is published, its scheme is the common one, and receivers already have its verifiers; a scheme of billet's own would make every receiver write one.

**Sending the session's detail or a failure's reason.** Each may quote what a node, a store or a guest said, which no event carries.

## Follow-ups

- #1032 emits `context.needs_sign_in` through `appendEventTx`, with the context's external id and when it was probed.
- #1029 records, beside these events, an audit of who did what with an application's keys, sessions and contexts.
