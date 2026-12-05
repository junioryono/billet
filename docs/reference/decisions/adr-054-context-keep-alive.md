# ADR-054: A context is kept signed in by a probe in its own engine, saved only on proof

Accepted, 2026-12-05. Issue #1032, building on [ADR-042](adr-042-browser-engine.md) (the engine in the guest), [ADR-046](adr-046-browser-contexts.md) (contexts and their one writer), [ADR-047](adr-047-browser-sessions.md) (sessions) and [ADR-053](adr-053-application-events.md) (an application's events). Built: the keep-alive's schedule and its runs in the ledger, the engine's probe and the node wire's command for it, the controller's firing, probe and save rule, the API's routes, and `context.needs_sign_in`.

## Context

A site's sign-in ends unless it is used: a session cookie expires, or a site signs out a profile it has not seen for some days. An application whose end users sign in once, in a live view, and whose work then runs from the saved context, finds the context signed out the next time it needs it, usually when nobody is there to sign in again. It wants billet to use the context on a schedule so the sign-in stays fresh, and to be told, once, when it has ended anyway, so it can ask its end user back.

Using a context means starting a session from it, which writes its profile. A session whose page found the context signed out would save a signed-out profile over the signed-in one the end user left, so whether to save cannot be the schedule's decision alone.

## Decision

**A keep-alive is a context's schedule** (`browser_keepalive_schedules`, migration 122): its interval, between the deployment's `min_every` (at least an hour) and `max_every`, and its probe. Each slot is fired once by the controller, as a persisting session of the context recorded with its run in the transaction that moves the schedule to its next slot (`alloc.FireKeepAlive`; `browser_keepalive_runs`' unique index on the context and the slot), so a slot fired again, by a later pass or another controller, is refused. Its session is chosen as any of the context's is (its pinned golden while that is published, its pinned identity whole), counts against its application's quotas, has no key, never idles before its probe, and asks its release at its own `lifetime` however its run went. A slot nothing can run (the context's writer holds it, a quota, no room, nothing saved yet) is skipped and recorded with why; the next is counted from it.

**The probe is the guest engine's**, a control operation of its own (`probe`, ADR-042's line protocol), never CDP from the plane: the engine already holds the session's browser and answers only from closed sets, and a probe run from the plane would need a CDP stream to every keep-alive session and would carry the page's answer across the wire. It opens the application's https URL in a new target of the session's browser, waits for the page to load, and polls a fixed script built with the two selectors as JSON literals, never spliced: `signed_in` when only the signed-in selector matches, `signed_out` when only the signed-out one does, each only once every reading has said it for two seconds (a page that shows a sign-in link before its script finds the account, or an account shell before its redirect to the sign-in form, answers nothing on a moment, and one still settling at the probe's bound is `not_loaded`), and `unknown` with a closed reason otherwise (`neither`, `both`, `not_loaded`, `navigation_failed`, `invalid_selector`). Nothing of the page is answered, logged or kept. An engine older than the probe refuses the operation as malformed, which its node answers `unknown` `not_offered`, and the plane places a keep-alive's session only on a node at the probe's wire (`VersionBrowserProbe`).

**Each answer needs positive evidence, and only `signed_in` is saved.** A session whose probe proved it signed in is released and saved as any persisting session is, its save a new READY version. Any other answer, or none within twice the probe's bound, releases it without a save, so the READY version the end user signed in to is kept: a sign-out saved would replace it with a profile that is signed out, and an unknown saved could.

**A sign-out is told once.** The probe's `signed_out` is recorded with the READY version it was seen on, and `context.needs_sign_in` is appended to the application's event log in the same transaction only where that write is what moved the keep-alive into needing a sign-in, or found a newer version signed out than the one it was told of (its end user signed in again, and that sign-in ended too). Until a newer READY version exists (its end user signed in again through a live view, and that session saved), each slot is skipped as `awaiting_sign_in`, since a run would find the same and spend a session saying it. A later `signed_in` clears it. An answer of a run fired under settings the application has since replaced changes nothing of its keep-alive.

**An unknown is tried again and never told.** A transient reason backs off, ten minutes doubling to the keep-alive's own interval; one no asking again changes (`not_offered`, `invalid_selector`) pauses the keep-alive until it is set again. `not_offered` names its way forward: an operator retires the context's pinned browser golden, and the context moves to the newest on its next persisting session (ADR-046).

**The cap is the deployment's** until a run records its own egress (#1027): no more than `max_per_window` keep-alive sessions start within any `window`, counted in the transaction that records each, and every slot is spread across a window's jitter, so contexts set together do not start together and no one address carries a burst.

**A keep-alive's session is billet's.** It is listed with `keep_alive` and no CDP endpoint, and CDP, a live view and a release are refused `409 keep_alive_session` whatever the key carries; only the controller releases it.

## Rejected

- **A JavaScript predicate the application writes.** It would run the application's code in its end user's signed-in page, whatever it reads or sends, and its answer would be whatever it returned. Two selectors and positive evidence say only which of two things a page shows.
- **Saving every run's profile**, as a person's persisting session does. A run that found the context signed out would overwrite the sign-in it was meant to keep.
- **Asking the end user on any unknown.** A site that is slow, down or rearranged says nothing about the sign-in; telling an application its user must sign in again on a guess spends the one thing it cannot get back.
- **A cap per egress address**, which is what a site sees. A session's egress is its node's until #1027 records a run's own, so the deployment's count is the only one that holds.

## Follow-ups

- #1027 records each run's egress, so the cap can be an address's.
- Real Chrome's answers are measured in [the keep-alive record](../records/browser-keepalive.md).
