# Browser sessions

An application's browser session ([#1022](https://github.com/billet-dev/billet/issues/1022)) is a Chrome an application drives over CDP, for its end users, on this deployment's Firecracker nodes: a fork of a browser golden in a network namespace of its own, started from a fresh profile (or from one of the application's [browser contexts](applications.md#browser-contexts)), and destroyed after its run. This page is the operator's side: turning sessions on, the nodes that run them, their goldens, and what a session costs and how it ends. What an application does with its key (starting a session, driving it over CDP, handing an end user a live view) is in [Applications](applications.md#browser-sessions), and why it works as it does in [ADR-047](../reference/decisions/adr-047-browser-sessions.md).

## Turning sessions on

Sessions run where the control plane has `server.browsers` ([configuration](../reference/configuration.md)) and its edge serves applications' keys ([The edge](edge.md), [Applications](applications.md#turning-keys-on)). Absent `server.browsers`, no new session is accepted; a session an earlier configuration already placed is still started or released as it was asked, and settled. The block names:

- `golden_images`, the only images a browser golden may boot: an image carrying the browser engine and the licensed `google-chrome` component ([guest images](guest-images.md), [ADR-042](../reference/decisions/adr-042-browser-engine.md)), which the node that pulled it accepted (in its own `images.accept` or the control plane's) when it completed the image;
- `max_vcpu` and `max_memory`, which bound a golden's shape, and so every session restored from it;
- `sites`, the sites a session runs at, each one of the deployment's `sites:`, written once (absent, every site; a key written with no list, or an empty entry, is refused): a session is placed only on a node registered at one of them and its start delivered only to a process at one, and a browser golden is built only at one; a session not yet recorded running at a site the list no longer names is released (`site_not_offered`), ending on its VMM's proof where its node took its start, while one recorded running runs on until it is released. A node's site is its own configuration's word (`node.site`), which its control plane holds to a declared site and its store, so this keeps sessions off a node only as far as that node says where it is. A deployment that keeps its end users' sessions off a home node lists the sites its other nodes are at, and the home node names its own. When the list narrows, build the browser goldens again at a listed site and retire those kept only at a dropped one: no session is placed from those, and a context pinned to one starts none until it is retired;
- the timeouts, each at least `30s`: `idle_timeout` (`5m`) and `lifetime` (`1h`) when a request names neither, `max_idle_timeout` (`30m`) and `max_lifetime` (`24h`) as the most one may name, `interactive_idle_timeout` (`15m`, up to `max_interactive_idle_timeout`, `2h`) for a session its request marks `interactive`, and `start_timeout` (`3m`) for a start not proved by then.

A timeout only asks for the session's release: it ends when its VMM is proved gone, never on the clock.

## The nodes that run them

A session runs only on a Firecracker node at wire 66 or newer (wire 68 for a session of a [browser context](applications.md#browser-contexts)) that said it runs them. A node works that out once, when it starts, and says the same at every registration until it restarts; it checks again before each launch, and refuses one it cannot start. It runs them when all of these hold:

- `node.firecracker.workspace_network` is set, the range a session's veth takes its address from, as a workspace's does ([Workspaces](workspaces.md#firecracker));
- its egress host is ready, since a session's egress is watched ([Egress](egress.md));
- no route on the host conflicts with the range, and the host's rules around a session's namespace are in force;
- its provider has a root disk that restores goldens, and names the golden store it shares through.

Where `server.workspaces.network.egress.require_own_address` is set, a session, and a browser golden's build, is placed only on a node whose newest registration said it learned its own public address and refuses it, and its start is handed only to a process that said so ([#1511](https://github.com/billet-dev/billet/issues/1511), [Workspaces](workspaces.md)); a node that learns its address starts no session until it has learned one, and is placed none meanwhile, whether or not that is required. A start asked again of a node whose process has since said less is held and answered not attempted, and the session stays `starting` until its start's timeout releases it.

A session is placed only on such a node at a site `sites` names (when it names any), whose golden store is its golden's and whose fingerprint for the golden's image is the golden's exactly, and, until the golden is shared through its store, only on a node holding a copy of it.

A session's network is a namespace of its own. Its egress is open, since it reaches whatever site its application sends it to, and a node refuses a command that names a list of destinations: none is offered yet. The host's forward chain around every workspace namespace (in `inet billet_workspace`) drops a session's traffic to the IPv4 ranges no workspace opens a connection into (`10.0.0.0/8`, `100.64.0.0/10`, `169.254.0.0/16`, `172.16.0.0/12` and `192.168.0.0/16`), and IPv6 never leaves it; the host also drops a session's traffic to the workspace range and the guests' bridge networks, and holds what it may send the host itself to what a session needs; any other range your network routes may be reachable from a session, so keep what a session must not reach behind your own boundary. Its resolver answers are observed where the node can observe them, which is best effort: a node that cannot start observing says so in its log and still starts the session, while one that could not tell whether the session's rules were installed refuses the launch. Its connections are not tracked destination by destination, as a job's are.

A node runs a session's start on its command loop, after the launches and destroys already running beside the loop have finished, so starts are serialized there, whatever the node's room. On the reference node a start (the restore, the engine and Chrome's start) took 6.9 s to 25.9 s in the runs sampled ([the browser sessions record](../reference/records/browser-sessions.md)), most of it Chrome's own start under the node's load; the loop is held at least that long. [#1132](https://github.com/billet-dev/billet/issues/1132) tracks starting them beside the loop.

## Browser goldens

A session is restored from a browser golden, built once from one of `golden_images` and captured at its hold, as a workspace's golden is ([Workspaces](workspaces.md#goldens)); it has no repository, and no workspace is restored from it.

```bash
billet workspaces goldens build --browser --image ubuntu-2404-x64@verified --vcpu 2 --memory 4GiB --by alice
billet workspaces goldens
billet workspaces goldens retire <golden>
```

A session that is not a context's is restored from the newest published browser golden it can be placed from (one just published may not yet be on a host that runs sessions, so an older one starts meanwhile), at that golden's shape. A session of a context runs on the golden its context is pinned to while that golden is published, and answers that golden's placement, even while a newer one has room; a pinned golden the configuration no longer offers starts none of its context's sessions until it is retired or offered again ([ADR-046](../reference/decisions/adr-046-browser-contexts.md)). Build a new golden when the image moves (a new Chrome, a new engine), and retire the old once nothing needs it: a golden is removed only once nothing restored from it is still charged.

## What a session costs, and how it ends

A session is charged to its node as a workspace compute of kind `browser_session`, at its golden's vCPUs and memory, from its placement until its VMM is proved gone, and to its application's quotas (`concurrent_sessions` and `sessions_per_minute`, [Applications](applications.md#quotas)) in the same transaction that records it. Every capacity sum, every drain and every compute barrier counts it, and a node never sweeps it or recovers it as an orphan.

It moves through `starting`, `running`, `releasing` and then `released`; one whose VMM is proved gone with no start ever recorded for it ends `failed`, whether its node proved it started nothing or its release was carried out before a start was proved; one whose start proof arrives while its release is under way records the start and ends `released`. It is asked to release:

- on its application's request;
- after its idle timeout, the time since its last activity (a CDP connection open or in use, or a live view open);
- at its lifetime;
- when its start is not proved within `start_timeout`;
- when its application is removed;
- when its site leaves `sites` before its start was recorded (`site_not_offered`);
- when the saved version its start is to restore went with its deleted context, or is kept in a store whose identity is not this control plane's (`context_unavailable`); a store this plane is no longer configured with at all is could-not-tell, and asked again.

Deleting a context ends what its saved versions can give: a session admitted to start from one is released when its start finds it gone (`context_deleted`). It releases nothing else: a session already running from the context runs on, and one admitted from a context with no saved version yet may still start, until something above asks for its release, so release them explicitly when you mean them to stop. A context whose persisting session is running cannot be deleted.

Its application is told each of these as an event, in the transaction that records it: its start, a release its idle timeout asked for, its end (`session.ended`, or `session.failed` for one that never ran), a save made ready or lost, and a live view opened ([Events and webhooks](applications.md#events-and-webhooks)).

A release asks its node to stop the VMM, and waits for the node's proof that it stopped; a node that does not answer gives none, and the session stays `releasing`, or `starting` with its `release_reason` already set when its start was handed to a node that has not answered since, charged either way until the proof. A session whose start was never handed to a node needs no proof. Apart from a release, a running session whose node answers twice, across a grace, that it has no such instance is settled as gone. A running session that persists to a context saves its profile first, while it is `releasing` (one that never started has nothing to save, and simply no longer persists): a save not done within `save_timeout` fails, and the session is released without it (`save_lost`), its context keeping the version it had. A revoked key ends the key's CDP connections and live views, never the session.

## Keeping contexts signed in

`server.browsers.contexts.keep_alive` lets applications keep their contexts signed in ([Keeping a context signed in](applications.md#keeping-a-context-signed-in), [ADR-054](../reference/decisions/adr-054-context-keep-alive.md)); absent, a keep-alive is refused. Each keep-alive's slot starts a whole session: placed, charged and counted against its application's quotas as any session is, on a node at wire 90 or newer (whose engine runs the probe), for up to its `lifetime` (10 minutes by default) but usually under a minute, released as soon as its probe answers. Its save, on a proved sign-in, writes a version to the context store like any persisting session's.

What it costs is bounded in three places:

- `min_every` (6 hours by default, at least an hour) is the most often an application may ask for any one context;
- `max_per_window` keep-alive sessions at most start within any `window` (60 an hour by default), across every application; a slot past the cap waits for room, and slots are spread across a window's jitter so contexts set together do not start together. Every keep-alive session reaches its site from its node's address until a run records its own (#1027), which is why the cap is the deployment's;
- `probe_timeout` (60 seconds by default, at most 2 minutes) bounds each probe, and a session whose probe is not answered within twice that is released.

A keep-alive's session is the control plane's: it is listed with `keep_alive` and refused to CDP, a live view and an application's release. Its runs are kept 30 days, and `GET /api/v1/browser/contexts/<id>/keep-alive` says the newest. A keep-alive paused `not_offered` names a context pinned to a browser golden whose engine does not probe: retire that golden (`billet workspaces goldens retire`), and the context moves to the newest on its next persisting session.

## When a session does not start

- **`503` at its start:** read its message first. Either may leave the outcome unknown: a start tries each browser golden in turn, and a refusal for room on one can stand for a write whose outcome was not read on the next, so list the application's sessions before asking again, or a second may be started and charged. One that says the session could not be read or recorded just now is the ledger's. One that says nothing can take it now is placement: check that a node at a site `sites` names (when it names any), and that said it refuses its own public address (when `require_own_address` is set; `billet status` names each node's answer), runs Firecracker at wire 66 or newer (68 for a context's session) and says it runs sessions (each item under [The nodes that run them](#the-nodes-that-run-them)), that a browser golden is published, and that a node has room for its shape.
- **`failed` soon after `starting`:** read the session's `release_reason` first (`explicit`, `absolute_timeout`, `application_removed`, `failed_start` for a start not proved within `start_timeout`, `operator`, `context_deleted`, `context_unavailable`, `site_not_offered` or `keep_alive`, a keep-alive's session whose probe answered or could not; `idle_timeout` is only a running session's, which ends `released`): a session released before its start was proved ends `failed` too, whether or not a node was ever asked. One with no release reason ended when its compute did with no start recorded: the ledger's record of its compute says how (the node's proof that the start started nothing, `the node proved nothing started: …` and what it answered; its node answering twice that it had no such instance, before the start was recorded; or an operator's `force-gone` on a decommissioned host). When the guest's engine answers that it is too old, that it has no Chrome, or another answer it can never change, the node destroys the fork and then answers that nothing started once it finds the fork gone (a destroy that fails leaves the outcome open, and the compute charged): most often the golden's image does not carry a Chrome that runs, because the node that completed the image did not accept `google-chrome` then. An engine that never listens (an image that predates the engine, or a guest whose engine never started) is asked again until a timeout releases the session: `start_timeout` (`failed_start`), or a lifetime that ran out before it (`absolute_timeout`); when both have passed by the controller's next look, `failed_start` is the one recorded.
- **`releasing` that does not end:** the node has not proved the VMM gone, or a persisting session is still saving. The session stays charged until the proof, as a workspace would. For a host that is gone for good, decommission it, and then record that its compute is gone with `billet workspaces force-gone <compute> --by NAME` ([CLI](../reference/cli.md)): the decommission alone does not settle it.
