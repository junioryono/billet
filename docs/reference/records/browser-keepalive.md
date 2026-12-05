# Context keep-alive

What a real Google Chrome answered to the engine's signed-in probe, measured for #1032 on 2026-12-05, and which tests prove the control plane's half. The decision is [ADR-054](../decisions/adr-054-context-keep-alive.md); the engine is [the browser engine record](browser-engine.md)'s.

## Where it ran

The shared Linux test host (Ubuntu 24.04, kernel 7.0, 16 vCPU, 32 GiB), in an `ubuntu:24.04` container carrying Google Chrome 158.0.8127.107 (`google-chrome-stable` from Google's repository), `xvfb`, `fonts-dejavu-core`, `sqlite3` and a `billet-browser` system account, with Docker's seccomp and AppArmor profiles unconfined as the browser engine record describes, under the host's heavy lock. `internal/guestbrowser/realchrome_test.go` ran as root with `BILLET_TEST_CHROME=/opt/google/chrome/chrome`; every real Chrome test passed, the six that predate the probe included (`TestRealChromeRestoresAPackFromAnotherHost` skipped, since it needs a pack from another container). **Not measured: a keep-alive session in a real Firecracker guest.** That needs a guest image carrying this engine, which none published yet does; the restore, the start and the save it would exercise are the browser sessions' and contexts' records', and nothing of them changed.

## What the probe answered

`TestRealChromeProbesASignIn` serves a site on the container's loopback whose account page shows `<div id=account>` to a profile holding its two sign-in cookies and answers `302` to its sign-in form otherwise, and asks the engine's probe with `signed_in` `#account` and `signed_out` `form[action="/login"]`.

| Page | Answer | Time |
|---|---|---|
| the account page, signed out (the site's `302` to its form) | `signed_out` | 2.073 s |
| a page showing both selectors, within 10 s | `unknown`, `both` | 10.001 s, the bound |
| a page showing neither, within 10 s | `unknown`, `neither` | 10.001 s, the bound |
| the account page with `signed_in` `div[` | `unknown`, `invalid_selector` | 26 ms |
| the account page, once the profile signed in through the form | `signed_in` | 2.072 s |
| a page that adds `#account` 1.5 s after it loads | `signed_in` | 3.602 s |
| a port nothing listens on, within 10 s | `unknown`, `navigation_failed` or `not_loaded` | |

The page is read from an isolated world of the probe's own on its main frame, which shares its DOM and none of its script's globals, and this run proved it works on a real page: every answer above was read there. A sign-in or a sign-out is answered only once every reading has said it for two seconds, which is the two seconds each definite answer took beyond its first reading: before that settle was added, the same pages answered in 26 ms (`signed_out`), 44 ms (`signed_in`) and 1.536 s (the late render). So a redirect to a sign-in form is evidence of a sign-out, a selector the browser refuses is told apart from one that matches nothing, an ambiguous or empty page runs to its bound and answers `unknown` rather than guessing, and a page that renders its account late is still read signed in. The engine's log held neither the page's text nor a selector.

## What the tests prove of the control plane

- **A slot fires once, inside the cap.** `TestAKeepAlivesSlotFiresOnce` (the same slot fired again is refused; a host below the probe's wire is placed none; no key mints a live view of its session), `TestConcurrentKeepAlivesNeverExceedTheWindowsCap` (four contexts' slots fired at once against a cap of two, under `-race`), in `internal/alloc`.
- **A sign-out is told once.** `TestNeedsSignInIsRaisedOncePerSignOut` reads the application's event log: three `context.needs_sign_in` across four sign-outs, one for each version found signed out and none for the re-record of one, each with exactly its context's id, its `external_id` and `probed_at`.
- **Only a proved sign-in is saved.** `TestAKeepAliveSavesAProvedSignIn`, `TestAKeepAliveNeverSavesASignOutAndSaysItOnce`, `TestAKeepAlivesUnknownBacksOffAndNotOfferedPauses`, `TestAKeepAliveProbeThatNeverAnswersEndsUnknown` and `TestAKeepAliveSkipsASlotItsContextsWriterHolds`, in `internal/browserctl`, drive the controller over a fake wire: the probe's command, its fence and its bound; the save asked only after `signed_in`; a sign-out's slot after it skipped `awaiting_sign_in`; an unknown's back-off and `not_offered`'s pause; an answer that is not a probe's asked again within its bound and then released unknown, nothing saved.
- **The wire.** `internal/nodeplane`'s probe tests cut the probe's bound to what is left of it when a node takes it, and refuse it to a node below its version; `internal/nodeclient`'s run it beside a destroy that holds the loop; `internal/node`'s answer an engine older than the probe `not_offered`.
- **The API and the edge.** `internal/api`'s keep-alive tests check every answer against the OpenAPI document; `TestAKeepAlivesSessionOpensNoCDP` in `internal/app` refuses its CDP.
