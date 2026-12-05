# Applications

An application is a program that calls the control plane's API with a key of its own: an operator's own backend, which starts browser sessions for its end users (#1022), keeps their signed-in browser state (#1023) and hands an end user a live view (#1026). It is never a person, and nothing a person may do (read jobs, act on a workspace) is open to it. [ADR-044](../reference/decisions/adr-044-applications.md) records why it works as it does.

This page covers registering one, making and revoking its keys, setting its quotas, and the browser sessions its keys start. A key reaches `GET /api/v1/application`, which says what the application and the key may do, and, where the control plane runs browser sessions, the routes below.

## Turning keys on

The edge takes an application's key only when `server.edge.applications` is set:

```yaml
server:
  edge:
    # ... listen, public_url, github or oidc, as for any edge
    applications:
      defaults: {contexts: 1000, concurrent_sessions: 5, sessions_per_minute: 30}
      ceilings: {contexts: 100000, concurrent_sessions: 1000, sessions_per_minute: 600}
```

Both maps may be left out, and each value in them: what is not written takes the built-in value shown. Without the block a key is refused as a bearer token nobody vouches for, and nothing else changes. The edge serves only with a sign-in configured ([The edge](edge.md)), so an edge for applications alone still names GitHub sign-in or an issuer.

## Registering an application

On the controller's host:

```console
$ billet applications create --name backend --owner acme
Registered application 7c1f…, "backend", owned by "acme" (4242). Make it a key with `billet applications keys create 7c1f… --scopes ...`.
```

The owner is one of the accounts the deployment serves: an organisation target's organisation, or a repository target's owner. billet reads its GitHub id through the installation that serves it and records the application by that id, so a renamed account stays the owner. A name is unique among the applications that stand, and the commands take an application by its id or its name.

Registration is the operator's alone for now: an organisation's admin cannot register one through the API, because nothing billet holds can prove who an organisation's admins are (the [workspace secrets record](../reference/records/workspace-secrets.md) has the measurement).

## Keys

```console
$ (umask 077; set -o noclobber; billet applications keys create backend --scopes browser:sessions,browser:live-view --label production > backend-2026-12.key)
Made key 0e9a… (bak_Xq3v9LmP) of application "backend", carrying browser:live-view, browser:sessions.
WARNING: this key is shown once and never again; billet keeps only its hash. Store it now where the application reads it.
```

A key that also reaches sessions of [browser contexts](#browser-contexts) (starts one from a context, releases one that persists, drives one over CDP or mints its live view) carries `browser:contexts` too. The key is printed once, alone on stdout, so it can go straight to where the application reads it (the `umask` makes the file the shell creates for it readable by you alone, and `noclobber` refuses to write over a file already there, so an earlier key is never lost and a file someone else could read is never reused); billet keeps only its SHA-256 and cannot show it again. If stdout cannot be written, the command fails and names the key it made, for you to revoke. `--expires-in`, when given, is a positive duration; leave it out for a key that lasts until revoked. A key carries one or more of these scopes, fixed when it is made:

| Scope | Lets the application |
|---|---|
| `browser:contexts` | create, read and delete its saved browser state, and, beside each scope a session's route needs, reach a session of a context: start one from a context, release one that persists, drive one over CDP, or mint its live view (#1023) |
| `browser:embed` | set the sites that may frame its sessions' live view, its [embed origins](#embedding-the-live-view) (#1026) |
| `browser:sessions` | start, read and release its browser sessions (#1022) |
| `browser:live-view` | mint the short-lived live view a session's end user is shown (#1026) |
| `events:read` | read its events from the stream, `GET /api/v1/events` ([Events and webhooks](#events-and-webhooks), #1028) |

The application presents it as `Authorization: Bearer bak_…` on `/api/v1` and nowhere else; never in a URL, and never to MCP, which refuses it. A key may expire (`--expires-in 2160h`) and by default does not. An application holds at most twenty standing keys, so rotating a key means making the new one, moving the application to it, and revoking the old one.

`billet applications keys list backend` shows each key by its id and its listed prefix (`bak_` and its first eight characters), its scopes, when it was made and expires, and when it was last used, so a key nobody uses any more can be told from one in use before it is revoked. When a key was last used is written at most once a minute.

## Revoking a key

```console
$ billet applications keys revoke bak_Xq3v9LmP
Revoked key 0e9a…. It is refused on its next request, and the edge ends what it was running.
```

A key is named by its id, by eight or more of its id's first digits, or by its listed prefix. A key that leaked is revoked by itself without knowing its id: pipe it in, `billet applications keys revoke --stdin < leaked.key`. A whole key is never given as an argument, where every process on the host could read it, and the command refuses one.

A revoked key is refused on its next request. What it is running (a browser session's CDP connection, a live view) is ended by the edge within about two seconds, and otherwise within about thirty seconds, while the ledger answers (one that does not answer holds every check back): the thirty-second check reads the keys in use 256 to a read, so it holds however many keys hold streams until thousands do (a ledger that cannot answer 256 at once is read a key at a time, as it always was, and the bound then grows with the keys held); on a slow ledger the watch's other checks can delay it by up to twenty seconds more (#1204). A new request on the key is refused at once either way, since each request reads its key from the ledger; the browser session itself is not released, and ends by its own release or timeout.

## Quotas

Each application has three quotas: the browser contexts it may keep, the browser sessions it may hold at once (each counted until its compute is proved gone) and the sessions it may start in a minute. A new application takes `server.edge.applications.defaults`, and an operator changes one up to the ceilings. A quota the change does not name is left as it is, even above a ceiling lowered since, and the command says so; name it to lower it:

```console
$ billet applications quota backend --concurrent-sessions 50 --sessions-per-minute 120
```

A request past a quota is refused with `429 Too Many Requests`, the code `quota_exceeded` and a `quota` member naming which quota refused it (`contexts`, `concurrent_sessions` or `sessions_per_minute`); the per-minute quota also sends `Retry-After`, in seconds.

## Browser sessions

Where `server.browsers` is set ([configuration](../reference/configuration.md)) and nodes run browser sessions, a key carrying `browser:sessions` starts, reads and releases its application's sessions. A session is a fork of a browser golden in a network namespace of its own, starting from a fresh profile or from one of its application's contexts, and destroyed after its run; it is charged to its application's quotas until its compute is proved gone. [Browser sessions](browsers.md) is the operator's side, and [ADR-047](../reference/decisions/adr-047-browser-sessions.md) why sessions work as they do.

| Route | What |
|---|---|
| `POST /api/v1/browser/sessions` | start one: a JSON object, every member optional. `interactive` marks one a person will watch; `idle_timeout_s` and `lifetime_s` ask for its release after that many seconds unused and at all (zero or absent is the configuration's default, more than its maximum is refused 400); `identity` gives the browser's chosen fields (`locale`, `languages`, `timezone`, `screen`, `window`, `scale`, `device`, `viewport`, `touch_points`, `mode`, `rendering`). `context_id` starts it from one of the application's [browser contexts](#browser-contexts), and `persist` saves its profile to that context at its release; a session of a context runs with the context's identity, so `identity` beside it is refused. Answers `201` with the session `starting`. A persisting start of a context another persisting session holds answers `409 context_locked`, and one whose save is in flight `409 context_not_ready` with `Retry-After`; a context that does not exist answers `404`, a quota `429`, and no room or no browser golden `503` |
| `GET /api/v1/browser/sessions` | the application's open sessions, or with `all=true` its ended ones too, newest first |
| `GET /api/v1/browser/sessions/<id>` | one session: its state (`starting`, `running`, `releasing`, `released`, `failed`), when it was made, started, ends at the latest and ended, why it was released, the browser it runs (`product`), the identity it was given and, under `guest_report`, what the guest reported of its own fields (`chrome`, `user_agent`, `cpus`, `device_memory`, `webgl_renderer`, `fonts`): the guest's word, never billet's. While it runs, `cdp_url` is where its CDP is reached. A session of a context names it (`context_id`), whether it saves to it (`persist`), and the version it starts from (`from_version`, chosen when it was recorded, absent for a fresh profile); `save_lost` says it was released without its save, which also ends its `persist`; a persisting session that never started ends its `persist` too, with no save to lose |
| `POST /api/v1/browser/sessions/<id>/release` | ask for its release, answered `202`; the session is `releasing` until its compute is proved gone, then `released`. A running session that persists saves into its context when released, so a key without `browser:contexts` is answered `403` |

Another application's session is answered as one that does not exist. A session is released on its application's request, after its idle timeout or lifetime, when its start is not proved within the configured bound, and when its application is removed; a timeout only asks for the release, and the session ends on its compute's proof.

### Driving a session over CDP

`cdp_url` is `wss://<edge>/api/v1/browser/sessions/<id>/cdp`. Connect to it as a WebSocket over HTTP/1.1, with the key as `Authorization: Bearer bak_…`, and speak the Chrome DevTools Protocol to the browser:

```js
const browser = await chromium.connectOverCDP(session.cdp_url, {
  headers: { Authorization: `Bearer ${process.env.BILLET_KEY}` },
});
```

The edge refuses a request carrying an `Origin`, so no web page's script reaches a browser, even one the edge served; a program's client sends none. It sends the browser a handshake of its own, made of the client's `Sec-WebSocket-Key` alone, so neither the key nor any other header reaches the guest, and answers the client with its own `101` once the browser has accepted, never with what the guest wrote. Nothing may follow the handshake on the connection before that answer. After it the edge carries the WebSocket's bytes both ways and reads none of them.

An open connection is the session's activity: its idle timeout does not run while one is open. It ends when the session stops running, when its key is revoked or its application removed (and what the client had sent but the browser had not yet read is dropped, never delivered), and when the edge stops. An application holds at most 64 open at once, and the edge 512.

### A session's live view

An application hands its end user one session's live view with a short-lived token, minted by a key carrying `browser:live-view`, and shows it in the viewer page the edge serves ([Embedding the live view](#embedding-the-live-view)); a program of its own may also open the view's WebSocket and speak its frames itself.

| Route | What |
|---|---|
| `POST /api/v1/browser/sessions/<id>/live-view` | mint a token: `mode` is `view` (the session's frames alone) or `input` (its frames, and the pointer, keys and text of the viewer holding input), and `ttl_s` how long it may open views for, 30 to 3600 seconds (absent, ten minutes). Answers `201` with `token`, shown once (billet keeps only its hash), `url`, the view's WebSocket, `viewer_url`, the page an end user is shown it in, and `subprotocol`. A session whose release was asked, or that ended, answers `409`, and so does one holding 16 tokens that may still open a view (a token of a key since revoked does not count), or 256 tokens in all; a session of a context answers `403` to a key without `browser:contexts` |
| `DELETE /api/v1/browser/live-views/<id>` | revoke a token; the views it opened end |
| `GET /api/v1/browser/sessions/<id>/view` | the view itself, a WebSocket the end user's viewer opens with the token: no key, and a request carrying an `Authorization` is refused. A view past its application's 64 opens nothing, so it takes input from no viewer already holding it |

The token never goes in the URL, where a log could keep it: the viewer offers two WebSocket subprotocols, `billet.live-view.v1` and `billet.token.` followed by the token, as a browser's `new WebSocket(url, ["billet.live-view.v1", "billet.token." + token])` does. A token opens views until it expires; a view already open ends when the token is revoked, when the key that minted it no longer stands (revoked, expired, or its application removed), or when the session ends, never at the expiry alone, since a person signing in takes minutes. A token that only expired stays revocable until its session ends, for a view it may have opened; a revoked one is forgotten an hour after its revocation, and every one of a session's when it ends.

The view's messages are the engine's live-view frames, one a message ([ADR-042](../reference/decisions/adr-042-browser-engine.md) defines them): a kind byte, a four-byte big-endian length, and the payload. The viewer is sent the session's screencast, its focused field, its pages and whether it holds input; a token of `input` also carries what the viewer sends (choosing the page, the pointer, touch, keys and text), each message exactly one frame of at most 64 KiB, and a token of `view` carries nothing the viewer sends. A viewer is a browser on the application's own site, so the edge accepts any `Origin`: the token, sent explicitly, is what authorises it. Every refusal of the token itself (never minted, another session's, expired, revoked, or minted by a key that no longer stands) answers `404`, alike. A view ends with close code `4401` when its token is revoked or the key that minted it no longer stands, `4409` when the session stops running, `4502` when the browser's engine does not finish a frame within ten seconds of its first byte, and `1001` when the control plane stops; an application holds at most 64 open at once, and the edge 512.

An interactive session (`interactive` at its start) idles for `server.browsers.interactive_idle_timeout` rather than `idle_timeout`, and an open view, as an open CDP connection, is its activity: its idle timeout runs only once the viewer leaves.

Each view's screencast is held to `server.browsers.view_bandwidth` a second (default 4 MiB, from 256 KiB to 64 MiB): the edge waits between frames for each frame's share of it, a second's burst allowed and no single wait longer than a second, and the browser's engine drops the frames that wait holds back, keeping only the newest. A frame larger than a second of the budget is carried at one a second.

### Embedding the live view

The live view is shown to an end user in a page billet's edge serves, `viewer_url` (`https://<edge>/browser/sessions/<id>/live`). It draws the session's screen, and for a token of `input` sends the person's pointer, touch, keys and text back; it says when the view ends and why. The page carries no credential: the token is handed to it after it loads, never in its URL, where a log or a browser's history would keep it. [ADR-050](../reference/decisions/adr-050-embeddable-live-view.md) records why it works this way.

**Embed origins.** A browser frames the page only for the sites its application names, each an https origin written exactly (`https://`, a host and an optional port other than 443, nothing after it), at most sixteen; with none, it is framed nowhere, and it still opens in a mobile app's WebView. The operator sets them, replacing the whole list each time:

```console
$ billet applications embed backend --origin https://app.example.com --origin https://staging.example.com:8443
Application "backend"'s sessions' live view may now be framed by: https://app.example.com https://staging.example.com:8443.
$ billet applications embed backend --none
```

and so may the application, with a key carrying `browser:embed`: `PUT /api/v1/application/embed-origins` with `{"origins": [...]}`, answered `200` with the list as kept (lower-cased and sorted), `400` naming an origin it refuses, and `429` (quota `embed_origin_changes`, with `Retry-After`) past six changes a minute, since each change is an application event the ledger keeps; a list equal to the one kept is answered without a change and counts nothing. `GET /api/v1/application` shows them as `embed_origins`, and `billet applications show` with each change. Whenever the edge cannot tell which origins a session's application names (the session does not exist, its application was removed, the ledger did not answer within two seconds, or holds a list billet did not write, which `GET /api/v1/application` then says with `embed_origins_unreadable` and `billet applications show` as unreadable), the page is framed nowhere. The edge keeps a session's origins thirty seconds once read, so a change of them reaches an open page's next load within that. A refusal names an origin by its place in the list and never repeats it, since a mistyped one may be a URL carrying a credential. The page may also be framed by a page that isolates itself (`Cross-Origin-Embedder-Policy: require-corp`).

**On a web page**, the application's backend mints a token and gives its page `viewer_url` and the token; the page loads billet's SDK from the edge and mounts the view:

```html
<script src="https://billet.example.com/browser/live-view/sdk.js"></script>
<div id="live" style="width: 100%; height: 640px"></div>
<script>
  const view = BilletLiveView.mount(document.getElementById("live"), {
    viewerUrl: session.viewer_url,
    token: session.token,
    onEvent: (e) => {
      // e.type is "connected", "input" (e.held: this viewer holds input) or "ended"
      // (e.why: revoked, session-ended, engine-lost, restarting, closed, lost,
      // unavailable or refused; e.code: the WebSocket's close code, or 0).
    },
  });
  // view.destroy() removes the frame, and gives no ending: the page asked for it.
</script>
```

The SDK makes an iframe of the viewer, waits for it to say it is ready, posts it the token addressed to the viewer's origin alone, and drops it. The page that mounts it must be one of the embed origins. The edge writes its own origin into the SDK it serves, so the SDK hands a token only to that edge's viewer, whatever `viewerUrl` it is given and however the page loads it (a script element, a module, a bundle of what the edge served): a page that builds `viewerUrl` from anything else cannot be steered into handing its token to another site, and a copy of the repository's file loaded later never replaces it. A copy taken from the repository rather than the edge names no edge, and holds `viewerUrl` only to a viewer page's shape, so pass it `viewer_url` exactly as billet answered it. A page holds one edge's SDK: the last one loaded is `BilletLiveView`, and it mounts only that edge's views. After the hand-off the view has its ready deadline again to connect, and ends as `unavailable` if it does not; a viewer whose document goes (a reload, a navigation) reports `lost` before it goes, and a frame that says it is ready again after the hand-off ends as `lost`. An ending the SDK gives itself (`unavailable`, `lost`) removes the frame before `onEvent` hears it, so a view the page was told had ended never connects afterwards; an ending the viewer reports (a revocation, the session's end) keeps the frame showing why. Either way the SDK lets go of its listener.

**In a React Native app**, copy `sdk/live-view/react-native/` (`BilletLiveView.js` and `protocol.js`) into the app; its peer dependencies are `react` and `react-native-webview`:

```js
import BilletLiveView from "./billet/BilletLiveView";

<BilletLiveView viewerUrl={session.viewer_url} token={session.token} onEvent={(e) => {}} style={{ flex: 1 }} />;
```

The WebView shows the viewer page and nothing else, keeps no cookie, cache or storage, and hands the page its token by calling the page's own function with injected script once the page has loaded.

**What the person does.** With a mouse, the screen is clicked, scrolled and typed into directly, and a paste types what was pasted. On a phone, one finger taps and scrolls the remote page; two fingers zoom and pan the picture without touching the page. When the remote page focuses a field, the viewer shows a real field of the same kind (a password field for a password, an email keyboard for an email, the page's own `autocomplete`), and a tap brings up the phone's keyboard: what is typed or pasted goes to the remote field and this field empties again, so nothing typed stays on the phone. A phone's password AutoFill offers the credentials saved for billet's domain, not the remote site's, so a saved password is picked from the password manager by hand or pasted. The view keeps and logs nothing it shows or is typed into it, and there is no recording.

**When it ends.** The page says why, and the SDK's `ended` event carries it: the token revoked or its key ended (`revoked`, 4401), the session stopped (`session-ended`, 4409), the browser's engine lost (`engine-lost`, 4502), the control plane restarting (`restarting`, 1001), too many viewers (`refused`), or a view that never opened, such as a token already expired (`unavailable`). A view does not reconnect: the application mints a new token and mounts it again.

## Browser contexts

Where `server.browsers.contexts` names a store ([configuration](../reference/configuration.md)), an application keeps its end users' browser state, a sign-in for instance, in contexts: each keyed by an external id the application chooses, saved by a persisting session and restored by the next session that names it ([ADR-046](../reference/decisions/adr-046-browser-contexts.md)). A key carrying `browser:contexts` creates, reads and deletes them; a session that starts from one, or saves to one, restores and writes its saved state, so its start needs both `browser:sessions` and `browser:contexts`, and a key with only the first is refused `403`. The same holds once it runs: CDP to a session of a context, a live view of one, and the release of one that saves (which writes the context) need `browser:contexts` beside their own scope, since the browser holds the context's sign-in.

| Route | What |
|---|---|
| `POST /api/v1/browser/contexts` | create one: `external_id` (required, 1 to 256 bytes of printable UTF-8, no leading or trailing space, and no U+FFFD, which a JSON decoder writes for each byte that is not UTF-8), `identity` (the browser's chosen fields, given whole, as a session's start takes them; absent, the control plane's default), `egress_pool` (recorded, not yet acted on, [#1027](https://github.com/billet-dev/billet/issues/1027)). `stealth` is refused `400`: it is not offered ([#1033](https://github.com/billet-dev/billet/issues/1033)). Answers `201` with the context `empty`. An external id one of the application's contexts already has answers `409 context_exists` with that context's id in `context_id`, and the `contexts` quota `429` |
| `GET /api/v1/browser/contexts?external_id=<id>` | the application's context of that external id, as a list of none or one |
| `GET /api/v1/browser/contexts/<id>` | one context: its `status` (`empty`, `ready`, `saving`, `failed`, `locked`), its `identity` and, once a version is ready, the guest's own fields its saving session reported under `guest_report`, the Chrome build the browser that saved it reported (`chrome`, the guest's word, which the pin holds to), and under `ready` the version's id, when it was saved and its profile's size. Never its contents |
| `DELETE /api/v1/browser/contexts/<id>` | delete one, answered `200` with the context as it stood and `deleted_at`. While a persisting session holds it the answer is `409 context_locked`: release that session first |

Another application's context is answered as one that does not exist, and a lookup of its external id as an empty list.

A context has one writer at a time: its open persisting session. While that session runs, a second persisting start is refused `409 context_locked`, and a start that does not persist runs from the context's ready version beside it. Once the writer's release is asked its profile is saved, within `save_timeout`, before its VMM stops; meanwhile a persisting start is refused `409 context_not_ready` with a `Retry-After` of the save's remaining time, from 1 to 30 seconds. A version is `ready` only once its sealed object was written to the store, read back and verified; a save that fails or runs out of time leaves the context's ready version as it was, and the session says `save_lost`.

A context is pinned to the identity its first ready version was saved with: every later session runs with it, on the golden it was saved on while that golden is published. Once it is not, the next persisting session runs on the newest browser golden, and its save moves the pin forward, never to an older Chrome. While the pinned golden is published but `server.browsers` no longer offers it (its image dropped from `golden_images`, or its shape past `max_vcpu` or `max_memory`), no session of the context starts, answered `503`: retire that golden, or offer it again, and its sessions start.

Each version is sealed on the control plane under its context's own data key before it is kept, so the store holds ciphertext alone and a node holds no key. A deletion destroys that key in the transaction that deletes the context, so a copy of its objects taken before cannot be opened afterwards; the objects themselves are removed from the store later, by the controller.

### Keeping a context signed in

A site's sign-in ends unless it is used. Where `server.browsers.contexts.keep_alive` is configured ([configuration](../reference/configuration.md)), an application may ask the control plane to use a context on a schedule (#1032, [ADR-054](../reference/decisions/adr-054-context-keep-alive.md)): at each slot it starts a short persisting session of the context, opens a page of the site the application names, and reads whether the page shows the profile signed in or signed out. A proved sign-in is saved as the context's new ready version, refreshing it; anything else saves nothing, so the version the end user signed in to is kept.

| Route | What |
|---|---|
| `PUT /api/v1/browser/contexts/<id>/keep-alive` | set it, or replace it: `every_s`, the interval, within the deployment's `min_every` and `max_every`; and `probe`, with `url` (an https page of the site, at most 2048 bytes, with no user information), `signed_in` and `signed_out` (CSS selectors of 1 to 1024 printable characters, different from each other, each of which only one of the two states shows). Its first slot is one interval away, spread across the deployment's window. Setting it again clears a pause; the same interval and probe set again keep their next slot, and a changed page or selector forgets what the old probe found |
| `GET /api/v1/browser/contexts/<id>/keep-alive` | read it: its `next_run_at`, why it is `paused`, what its newest definite probe found (`sign_in`, `probed_at`), whether a sign-out is still unanswered (`needs_sign_in`) and its `last_run`: the slot, its session, its `answer` and `reason`, or why the slot was skipped |
| `DELETE /api/v1/browser/contexts/<id>/keep-alive` | stop it, answered with it as it stood; a session already started finishes |

The routes need a key carrying `browser:contexts`; another application's context is one that does not exist, and a deployment that configures no keep-alive answers `501`.

A probe answers one of three things, each only on positive evidence:

- **`signed_in`**: the page showed the `signed_in` selector and not the `signed_out` one, reading after reading for two seconds. The session is saved and released.
- **`signed_out`**: the page showed the `signed_out` selector and not the other, after any redirect the site made, reading after reading for two seconds, so a page that shows a sign-in link before it finds the account is not read signed out. The session is released without a save, and `context.needs_sign_in` is told once, through [the events](#events-and-webhooks), with the context's id, its `external_id` and `probed_at`: once for each version found signed out. Ask the end user to sign in again through a persisting session's [live view](#a-sessions-live-view); until that session saves a newer version, the keep-alive's slots are skipped (`awaiting_sign_in`) rather than finding the same again.
- **`unknown`**, with a reason: `neither` or `both` selectors showed within the probe's bound, the page was `not_loaded` or its `navigation_failed`. Nothing is saved, nothing is told, and the next slot comes sooner, ten minutes after the first unknown and doubling to the interval. Two reasons pause the keep-alive until it is set again, since asking again changes neither: `invalid_selector` (the browser refused a selector; correct it) and `not_offered` (the browser golden the context is pinned to runs an engine older than the probe; its operator retires that golden with `billet workspaces goldens retire`, and the context moves to the newest on its next persisting session).

A slot is also skipped, and says why in `last_run.reason`, when the context has no ready version yet (`empty`), when a persisting session holds it (`locked`), when the application's quota refused the session (`quota`), or when no host had room (`no_capacity`); a slot skipped for a quota or for room is tried again after the same back-off as an unknown, and the others at the next interval. A keep-alive's session counts against the application's session quotas like any other.

A keep-alive's session is the control plane's: it is listed with `keep_alive: true` and no `cdp_url`, and CDP, a live view and a release of it are refused `409 keep_alive_session`. It is released when its probe answers, and at its own lifetime whatever happened. The deployment starts no more than `max_per_window` keep-alive sessions within any `window`, across every application. Its session is told to the application as any of its sessions is (`session.started`, `session.ended`, `session.failed`), each naming its `session_id`, which `GET /api/v1/browser/sessions/<id>` says is a keep-alive's.

## Events and webhooks

An application learns what happened to its sessions and contexts from its events (#1028), without polling each session: pushed to a webhook its operator sets, or read in order from a stream. [ADR-053](../reference/decisions/adr-053-application-events.md) records why they work as they do.

| Event | Told when |
|---|---|
| `session.started` | a session's start is proved: with `state` `running` it runs and its CDP endpoint may be reached; with `state` `releasing` its release was asked while it started, and it never runs for its application |
| `session.ended` | a session that ran ends, on its compute's proof; `release_reason` says why its release was asked |
| `session.failed` | a session that never ran ends: its start was not proved, or nothing started |
| `session.idle_timeout` | a session's release is asked because its idle timeout passed |
| `context.saved` | a persisting session's save is made `ready`: its context restores it from now on |
| `context.save_failed` | a persisting session that ran is released without its save; its context keeps the version it had |
| `context.deleted` | a context is deleted |
| `live_view.opened` | a live view's token opens its first view of its session; a viewer reopening with the same token tells nothing more |
| `context.needs_sign_in` | a context's keep-alive found it signed out ([Keeping a context signed in](#keeping-a-context-signed-in)); told once a sign-out, with `external_id` and `probed_at` |
| `webhook.test` | an operator tests the webhook; nothing happened |

Each event is told once, in the transaction that records what it tells, so it is told exactly when that committed. Its body is JSON, the same in a webhook's request and the stream:

```json
{"id":"5d0c…","type":"session.ended","timestamp":"2026-12-04T09:00:00Z","application_id":"7c1f…","seq":42,
 "data":{"session_id":"e077…","state":"released","release_reason":"idle_timeout"}}
```

`data` holds ids (`session_id`, `context_id`, `version_id`, `view_id`), closed words (`state`, `release_reason`, `mode`), a context's own `external_id` and billet's times, each absent where the event has none; never anything a browser's page or its guest wrote, so a session's failure says it failed and the session's record, read through the API, says why. `seq` is the event's place in the application's stream, counted from 1 in the order they were recorded. Events are kept a week.

### Reading the stream

A key carrying `events:read` reads the application's events after a place, in order:

```console
$ curl -s -H "Authorization: Bearer $BILLET_KEY" "https://billet.example.com/api/v1/events?after=41&limit=100"
{"events":[{"id":"5d0c…","type":"session.ended","seq":42,…}],"next":"42"}
```

`after` is the last page's `next` (absent, the start of what is kept), and `limit` 1 to 200 (absent, 100). `next` is the last event's place, or `after` again when nothing new came, so asking again with it misses nothing. An event billet cannot read back as it wrote it ends the page before it, and a page that would begin with it is answered 503: the stream is held at that event, never answered past it. A type a newer billet added is answered as it reads, and a field it added is left out.

### Setting a webhook

The operator sets where an application's events are pushed: an application never sets its own, since the control plane would then send requests wherever a key named, its own network included. The address is a credential, as an alert destination's is, so it is read from a file only you can read, or from standard input, and never given as an argument:

```console
$ (umask 077; printf '%s' 'https://events.example.com/billet/hooks' > hook.url)
$ (umask 077; set -o noclobber; billet applications webhook set backend --url-file "$PWD/hook.url" > backend-webhook.secret)
Set application "backend"'s webhook. Its receivers verify each delivery's webhook-signature with this secret (the Standard Webhooks scheme).
WARNING: this secret is shown once and never again. Store it now where the receiver reads it; ...
```

The address must be https, or plain http to a literal loopback address. Both it and the signing secret are sealed in the ledger under the application's own data key, and nothing billet prints shows either: `billet applications webhook show backend` says whether one is set, by whom, and how its deliveries stand. `set` again replaces the address and makes a new secret; `rotate-secret` makes a new secret and keeps the old one signing beside it for 24 hours, so the receiver can move to it without missing a delivery; `remove` destroys both, gives up on what was still owed, and keeps the events for the stream. Removing the application removes its webhook too. A webhook needs a sealing key (`billet sealing key init`, [Sealing](sealing.md)).

`billet applications webhook test backend` tells the webhook a `webhook.test` event and waits up to 30 seconds (`--wait`) for its delivery's outcome; a test is due at once and asked alone, so testing a receiver that still fails spends none of what its webhook is owed, and any delivered answer wakes everything that waited out an earlier failure, its tries as they are, so a receiver fixed meanwhile is delivered at the next look; the controller sends it, so a control plane must be running.

### Verifying a delivery

Each delivery is a POST of the event's body, signed as the [Standard Webhooks](https://www.standardwebhooks.com) specification describes, so its libraries verify it as written:

- `webhook-id`: the event's id, the same on every try of it; deduplicate by it, since a delivery may arrive twice.
- `webhook-timestamp`: when this try was sent, in seconds since the epoch; refuse one far from now.
- `webhook-signature`: `v1,` and the base64 of an HMAC-SHA256 of `<webhook-id>.<webhook-timestamp>.<body>` under the secret's bytes (the base64 after `whsec_`), one space-separated entry for each secret that signs; any one matching is enough.

```python
import base64, hashlib, hmac

def verified(secret, headers, body):
    key = base64.b64decode(secret.removeprefix("whsec_"))
    signed = f"{headers['webhook-id']}.{headers['webhook-timestamp']}.".encode() + body
    want = base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
    return any(hmac.compare_digest(part.removeprefix("v1,"), want) for part in headers["webhook-signature"].split())
```

### When a delivery fails

A 2xx is delivered. A 4xx other than 429, or a redirect, which is never followed, is given up on at once. Anything else (a 429, a 5xx, a timeout, a connection refused) is tried again after 30 seconds, then a minute, doubling up to an hour, ten tries in all, about three hours, and then given up on. Each try is bounded at ten seconds and sent one at a time to an application's webhook. The control plane looks for what is owed every five seconds, the application owed longest first, and starts a turn for each that has none under way, at most sixteen at once and each at most thirty seconds long, without waiting for any: a webhook that is slow or hangs holds its own turn, never another application's events, and no session or context waits on it. A failed try counts against everything the webhook is owed then, and moves all of it to the same wait: a webhook that does not answer is asked once a try, never once for each event, and what it is owed is given up on together after its tries. Before each send the control plane checks that the delivery is still owed to the webhook it opened, so a webhook removed or replaced in the middle of a turn is sent nothing more; the one send already under way may still reach it, and its answer counts for nothing the webhook that stands is owed. An event told while its webhook waits out a failed try waits with it. Setting a webhook over another sends what the other was owed to the new address, signed with the new secret, afresh: due at once, with tries of its own. Removing it gives up on what it was owed. A webhook whose sealed address or secret does not open counts a failed try; one whose host's keys are not there (a key file missing on a controller restored or promoted before its keys arrived, a key-management key disabled) counts none and waits a minute at a time for them, and anything still owed when its event's week is up is given up on, so nothing is kept for ever. A ledger restored from an archive numbers the events it tells from where the archive left off: a reader of the stream asking after a later place reads nothing new until the numbers pass it, so after a restore read from `after=0` and skip the event ids already seen. Events are delivered in the order they were recorded, but a retry can land after a later event: order them by `seq`.

What was given up on is reported: `billet applications webhook show backend` lists the recent ones with billet's own words for why (never anything the destination answered), `GET /api/v1/application` carries it under `webhook` for a key carrying `events:read`, the control plane logs it, and `billet_application_webhook_deliveries{state}` counts it ([Metrics](metrics.md)). Anything missed can be read again from the stream while it is kept.

## Removing an application

```console
$ billet applications remove backend
Removed application "backend" and revoked its 2 keys not yet revoked. Each is refused on its next request, and the edge ends what it was running.
```

A removal is for good, and it deletes the application's contexts and destroys their data keys in the same transaction. The application's record stays, with when and by whom, and its name may be used again. `billet applications show <id>` (by its id: a removed application's name no longer names it, and may name a new one) lists its keys and what was done to it (registered, its quotas changed, keys made and revoked, removed), never a key and never what a key was used for.
