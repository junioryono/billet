# Browser sessions

An application's browser session ([#1022](https://github.com/billet-dev/billet/issues/1022)) is a Chrome an application drives over CDP, for its end users, on this deployment's Firecracker nodes: a fork of a browser golden in a network namespace of its own, started from a fresh profile (or from one of the application's [browser contexts](applications.md#browser-contexts)), and destroyed after its run. This page is the operator's side: turning sessions on, the nodes that run them, their goldens, and what a session costs and how it ends. What an application does with its key (starting a session, driving it over CDP, handing an end user a live view) is in [Applications](applications.md#browser-sessions), and why it works as it does in [ADR-047](../reference/decisions/adr-047-browser-sessions.md).

## Turning sessions on

Sessions run where the control plane has `server.browsers` ([configuration](../reference/configuration.md)) and its edge serves applications' keys ([The edge](edge.md), [Applications](applications.md#turning-keys-on)). Absent `server.browsers`, no session starts, and any an earlier configuration left are still settled. The block names:

- `golden_images`, the only images a browser golden may boot: an image carrying the browser engine and the licensed `google-chrome` component ([guest images](guest-images.md), [ADR-042](../reference/decisions/adr-042-browser-engine.md)), which each node accepts in `images.accept`;
- `max_vcpu` and `max_memory`, which bound a golden's shape, and so every session restored from it;
- the timeouts, each at least `30s`: `idle_timeout` (`5m`) and `lifetime` (`1h`) when a request names neither, `max_idle_timeout` (`30m`) and `max_lifetime` (`24h`) as the most one may name, `interactive_idle_timeout` (`15m`, up to `max_interactive_idle_timeout`, `2h`) for a session a person signs in through, and `start_timeout` (`3m`) for a start not proved by then.

A timeout only asks for the session's release: it ends when its VMM is proved gone, never on the clock.

## The nodes that run them

A session runs only on a Firecracker node at wire 66 or newer that says it can now. It says so at each registration while all of these hold, and a session is placed on no other:

- `node.firecracker.workspace_network` is set, the range a session's veth takes its address from, as a workspace's does ([Workspaces](workspaces.md#firecracker));
- its egress host is ready, since a session's egress is watched ([Egress](egress.md));
- the range's routes are in place, and the host's rules around a session's namespace are in force;
- its goldens can be read.

A session's network is a namespace of its own that refuses every internal range. Its egress is open, since it reaches whatever site its application sends it to, and watched as any guest's is; a list of destinations is not offered yet.

A node starts sessions on its command loop one at a time, beside nothing but a job's launch and a destroy, so on the reference node it starts about one every seven to ten seconds whatever its room ([the browser sessions record](../reference/records/browser-sessions.md)); [#1132](https://github.com/billet-dev/billet/issues/1132) tracks starting them beside the loop.

## Browser goldens

A session is restored from a browser golden, built once from one of `golden_images` and captured at its hold, as a workspace's golden is ([Workspaces](workspaces.md#goldens)); it has no repository, and no workspace is restored from it.

```bash
billet workspaces goldens build --browser --image ubuntu-2404-x64@verified --vcpu 2 --memory 4GiB --by alice
billet workspaces goldens
billet workspaces goldens retire <golden>
```

A session is restored from the newest published browser golden a node can place it from (one just published may not yet be on a host that runs sessions, so an older one starts meanwhile), at that golden's shape. Build a new one when the image moves (a new Chrome, a new engine), and retire the old once nothing needs it: a golden is removed only once nothing restored from it is still charged.

## What a session costs, and how it ends

A session is charged to its node as a workspace compute of kind `browser_session`, at its golden's vCPUs and memory, from its placement until its VMM is proved gone, and to its application's quotas (`concurrent_sessions` and `sessions_per_minute`, [Applications](applications.md#quotas)) in the same transaction that records it. Every capacity sum, every drain and every compute barrier counts it, and a node never sweeps it or recovers it as an orphan.

It moves through `starting`, `running`, `releasing` and then `released`, or `failed` when its start was proved to have started nothing. It is asked to release:

- on its application's request;
- after its idle timeout, the time since its last activity (a CDP connection open or in use, or a live view open);
- at its lifetime;
- when its start is not proved within `start_timeout`;
- when its application is removed.

The release asks its node to destroy the VMM, and the session's charge ends on the node's proof the VMM is gone, or the host's positive absence twice across a grace. A revoked key ends the key's CDP connections and live views, never the session.

## When a session does not start

- **`503` at its start:** no node can take it now. Check that a node runs Firecracker at wire 66 or newer and says it runs sessions (each item under [The nodes that run them](#the-nodes-that-run-them)), that a browser golden is published, and that a node has room for its shape.
- **`failed` soon after `starting`:** the node proved the start started nothing. Its node's log names why: most often the image does not carry the engine or Chrome, or the node does not accept `google-chrome`.
- **`releasing` that does not end:** the node has not proved the VMM gone. The session stays charged until it does, as a workspace would; a node that is gone for good is decommissioned, as for any compute it held ([Nodes](nodes.md)).
