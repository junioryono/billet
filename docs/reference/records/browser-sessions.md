# Browser sessions

What an application's browser session did in a real Firecracker guest, measured for #1022 on 2026-12-01, and what the measurement found wrong before it could pass. The engine it runs is [ADR-042](../decisions/adr-042-browser-engine.md)'s, whose own record is [the browser engine](browser-engine.md).

## Where it ran

The reference deployment's Firecracker node, `ubuntu-01` (Firecracker v1.16.1, guest kernel 6.1.155, Ceph 20.2.0 client), beside its production guests, at a load average of 25 to 33 while the sessions ran. The guest was a session clone of the production generation `ubuntu-2404-x64@g20261117014811`, which carries the licensed `google-chrome` component (the node accepts it), with this branch's guest billet and agent, the engine's unit and its `billet-browser` account added, and its modes left as the image has them. Every image, snapshot, golden, jail and directory was named for the session (`irr-1022-*`) and removed afterwards.

`TestRealFirecrackerRunsABrowserSession` (`internal/provider/firecracker/realbrowser_linux_test.go`) builds a browser golden from that image and captures it, then, three times, restores a browser session from it with its egress watched, starts its browser over the engine's control port learning the guest's own fields, drives it over CDP on the engine's port 5154 through the VMM's vsock as a node's relay stream reaches it, loads `https://example.com/` through the session's own namespace, and destroys the session, finding it gone.

## What it measured

| | Session 1 | Session 2 | Session 3 |
|---|---|---|---|
| The restore, to a fork proved unique and released | 7.16 s | 5.45 s | 5.44 s |
| Then the engine listening (Chrome's path taken first, by the agent) | 0.42 s | 0.50 s | 0.37 s |
| Then the browser started, verified and its identity learned | 16.44 s | 12.79 s | 13.51 s |
| From the launch to a usable CDP endpoint | 24.03 s | 18.74 s | 19.32 s |
| A page from the network | 0.34 s | 0.35 s | 0.35 s |

The browser golden was built and captured in 20.3 s. After the hardening was narrowed (a link must stay inside Chrome's directory, a file with a second name and a mount below it are refused, and the engine starts whether or not the path was taken), two more sessions on the same image passed, 25.9 s and 8.4 s from the launch to a usable CDP endpoint, a page from the network in 0.34 s and 0.33 s: a real image's Chrome directory held nothing the narrower rules refuse. With the engine requiring the hardening's own proof before it runs Chrome (so a start proves the whole walk succeeded), a link's target held to plain names, and the sessions reached through the backend's browser dial, two more passed on the same image: 8.8 s and 7.2 s from the launch to a usable CDP endpoint, the golden built in 20.2 s. With the proof naming the Chrome it took and the dial connecting the VMM's socket under the lease's lock, two more: 8.6 s and 7.4 s. Run again on the code as merged (#1127, the merge of main's wire 65 included), two more: 10.2 s and 6.9 s, the golden built in 22.5 s. An earlier run on the same node, at a lower load, took 3.7 s to a released fork and 3.5 s more to a started browser, 7.3 s in all. Chrome's own start dominates: a 2-vCPU guest starting Chrome, its display and the engine's verification page while the host's production jobs hold most of its CPUs.

What the guest reported, as its own: `Chrome/157.0.8103.78` (the image's build, not the 158 the container test ran), 2 CPUs and 4 GiB of `deviceMemory` (the VM's shape), and the renderer `ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)`. Chrome ran under billet's guest kernel with its sandbox on, as `billet-browser`, never root.

Not measured by this test: a CDP client that is not the test's own and the live view, both measured through the edge below, and the start time at a quiet node over many runs.

## Through the edge, as an application and its end user reach it

Measured on 2026-12-02 on the same node, from the same image (its golden built again), with `TestRealFirecrackerBrowserSessionThroughTheEdge` (`internal/provider/firecracker/realbrowseredge_linux_test.go`). It puts billet's own edge (`edge.New`, its CDP and live-view routes, an application's key and an `input` live-view token) in front of the provider's dial of the guest's vsock, which is the dial a node's relay stream makes, and drives the session as an application does: Playwright (`playwright-core` 1.49.1, `testdata/drive.mjs`) connects with `connectOverCDP` and the key as a bearer token, loads `https://example.com/`, sets a sign-in form and focuses its field; the test then opens the live view with the token in its subprotocols alone, waits for a screencast frame, and types into the field the frame showed while Playwright waits for the text to arrive; the view is then held open for four minutes and the session destroyed and found gone.

| | |
|---|---|
| The golden built and captured | 79.7 s |
| The restore, to a fork proved unique and released | 5.5 s |
| From the launch to its browser started and its identity learned | 18.3 s |
| Playwright's `connectOverCDP` through the edge | 58 ms |
| `https://example.com/` loaded | 80 ms |
| From the field focused to the page's field holding the text typed through the live view (the view's dial, its first frame and the write included) | 322 ms |
| Frames the view streamed over the four minutes held | 400 (2.9 MiB, 1.7 a second) |

Chrome reported `157.0.8103.78`, as through the direct dial above. The view's frame rate is the screencast's on a page that does not change: Chrome sends a frame when the page paints, so a still sign-in form streams little, and a page that animates streams more.

**The hop this does not measure** is the node process's relay channel in front of a real guest: the plane opening a stream on the channel a node dials, and the node dialing the engine for it. For the live view that chain runs in `internal/e2e` against the simulated backend (`TestAnInteractiveSessionLivesWhileItsViewerWatches` opens a view through the edge over TLS, exchanges frames both ways and holds an interactive session alive across idle timeouts by the view's activity alone), and CDP's forwarding is tested at the edge (`internal/edge/browsercdp_test.go`) against a fake engine, and the node's own dial of the engine is the same `DialBrowser` this test calls, which the direct runs above measured. A second node process on this host could have closed the gap, and is refused: a node's egress reconciliation takes the host's rules as its own and would strip the production node's guests' rules (#1197). So the measurement runs in process, touching only its own guests, with no recovery, no sweep and no reconciliation, under the host's lock, with the host's whole ruleset listed before and after: the 217 lines of difference were the production node's own jobs (three ended and six started meanwhile, each matched in its log), none of the test's, and the host's workspace tables (`inet billet_workspace`, `ip billet_workspace_nat`) read back byte for byte. The real tests now keep those tables as they stood (`keepWorkspaceTables`); before #1247 they removed them at their end, which on a host where they were the production node's own would have taken them away from it. While a real session runs, its namespace's veth (`bw-*`) is on the host, and a production node that restarts meanwhile, an upgrade's rollback included, refuses to start until it is gone (measured on this host the same day, from another test's veth); so a real test runs under the host's lock and only while no upgrade of the host is under way. Through this run the production node's process did not restart.

## What a node can start in a minute

A node takes a session's start on its serial command loop: only a job's launch and a destroy run beside it, and a session's start holds the loop through the restore, the uniqueness barrier and the engine's start, 6.9 s to 10.2 s in the runs above. So one node starts at most about one session every 7 to 10 seconds, whatever its capacity, and any other workspace command queued behind a start waits too (#1132, the next browser item after #1022).

## What it found first

**No billet image could start Chrome.** Every start answered `internal`: the engine refuses a Chrome whose path passes a directory another account may write unless it is sticky, and a billet image keeps GitHub's modes, `/opt` at 0777 from the template's `configure-system.sh` and `/opt/google` at 0777 recursively from the completer, which applies the template's `chmod -R 777` to everything under `/opt` after it installs `google-chrome` (#584). Chrome's program itself was 0777. #1021's gate had been measured on a plain `ubuntu:24.04` root, never a billet image. A fork that starts a browser now has its agent run `billet guest browser harden`, as root and waited for, before it starts the engine and before anything of its owner's runs: each directory above Chrome's own that another account may write is made sticky, and Chrome's directory and everything in it loses group and other write, all by descriptor; the engine's check is unchanged. Images keep their parity for jobs ([ADR-042](../decisions/adr-042-browser-engine.md)).

**Over vsock, the CDP proxy ended every WebSocket it had just upgraded.** The upgrade answered 101 and the connection then read its end. The engine's vsock connection is an `*os.File`, whose errors are `*fs.PathError`; `net/http` tells the read it wakes on purpose, when a handler hijacks the connection, only by an error that is a `net.Error`, asserted on the error itself. So the server took that wake for a client gone, cancelled the request, and `httputil.ReverseProxy` closed the upgraded connection. Over TCP, where the container tests ran, the error is a `*net.OpError`. The connection now answers its errors as a socket does; `TestAWebSocketIsCarriedOverTheVsockListener` reproduces it on the shared host's vsock loopback, and failed before the change.

**A golden build was refused under load more often than not.** Eight builds in ten answered `the guest cannot be a golden (services)` at a load average near 30. Read from the builder's own disk, the hold's barrier had logged `could not stop what starts a service on demand: stop snapd.socket: ... signal: killed`: its stop of snapd's socket outran its bound while snapd was starting. It is #938's barrier, not this change, and is tracked in #1110; the measurement's clone masked snapd, which a browser golden does not use.

## The embeddable live view on a phone (#1026)

Measured on 2026-12-03 on the shared Linux test host, for [ADR-050](../decisions/adr-050-embeddable-live-view.md), with `TestRealLiveViewOnAPhone` (`internal/integration/liveviewer_real_linux_test.go`, driven by `testdata/liveviewer.mjs`), in a disposable `golang:1.26-bookworm` container carrying Google Chrome 158.0.8127.107, Xvfb and the `billet-browser` account, with seccomp and AppArmor unconfined as [the browser engine record](browser-engine.md) explains, and `CAP_SYS_ADMIN` for the driver's own PID namespace. billet's engine (`guestbrowser.NewEngine` and `ServeOn`, on loopback in place of vsock) ran Chrome as a phone (412 by 800, scale 2.625, five touch points); billet's edge (`edge.New`, over TLS) served its CDP, its view and its viewer page; an application's page on another origin, named as the session's embed origin, loaded `sdk.js` from the edge and mounted the view; and the person was Playwright's Chromium (`playwright-core` 1.49.1, the same Chrome) emulating a Pixel 7, as an account of no privilege.

| Step | What happened |
|---|---|
| The application drives its session over CDP | the session's page is a sign-in form (an email field with `autocomplete=username`, a password field with `current-password`) |
| The person opens the application's page | the SDK framed the viewer, posted the token once the frame said it was ready, and reported `connected` and `input` held |
| A tap on the remote email field | the remote field took the focus, and the viewer's mirrored field became an `email` input with `autocomplete=username`, focused in the tap |
| Typing `person@example.comx` and a Backspace | the remote field read `person@example.com` |
| A tap on the password field and a paste from the clipboard | the mirrored field became a `password` input with `current-password`; the remote field read the pasted password, and the mirrored field held nothing of it afterwards |
| Enter | the remote form submitted; the site was sent exactly the email and the password, and the engine's log held neither |
| The token revoked | the SDK reported `ended`, `revoked`, 4401, 1.06 s after the revocation (the edge's watch looks every two seconds) |
| A second token's view, then the session stopped | `ended`, `session-ended`, 4409, 7 ms after; the frame showed each end in its words |
| The application's page framing on an origin it does not name | the browser refused the frame, the SDK reported `ended`, `unavailable` after its ready deadline, and no token was posted |
| A page list carrying markup in a title (put in the engine's stream by the test, #1331) | listed as exactly that text, no element made and no script run on the viewer's origin |
| The token offered to another session's view | 404 |

**What it found.** The first run's tap reached the remote field and the viewer showed its mirrored field, but the field was still hidden at the moment of the tap, so its `focus()` did nothing and no keyboard would have come up; the tap now shows the field before it focuses it. The viewer's policy refuses `eval`, which Playwright's own polling inside a page uses, so the driver polls from outside. And the engine's list of pages never carries a page's title: it shows Chrome's name for the page before its title was read (its address), before and after the title changes (#1331, a follow-up to #1022); the viewer shows whatever the list holds as text.

**Not measured: a real WKWebView.** The React Native wrapper was not run on iOS: opening an Expo Go link on this Mac's simulator always asks a person to tap "Open", which a session cannot do unattended. The wrapper's message protocol and its token hand-off are unit-tested through JavaScript (`sdk/live-view/test`), and the hand-off rests on a function only the page's own origin or the native side can call, not on what a WebView reports as a message's source; the manual run is #1330.

## Lease commands while live views stream (#1026)

Measured on 2026-12-03 on the shared Linux test host under its heavy lock, with `TestLeaseCommandsWhileViewsStream` (`internal/e2e/liveviewlatency_test.go`, opt-in by `BILLET_TEST_MEASURE_VIEWS`): the real plane, wire, relay channel and node over the simulated backend, one session's engine streaming 256 KiB frames as fast as its viewers take them, and ten cycles of another session's start (its compute's launch, carried to the node over the long-poll) and release (its destroy), each timed from the API's answer to the ledger's record, first with no view open and then with the views streaming at their budget over the same node's relay channel.

| Views streaming | Start to running, p50 / p95 / max | Release to released, p50 / p95 / max | Each view after its burst |
|---|---|---|---|
| none | 102 / 151 / 151 ms | 102 / 103 / 103 ms | |
| 8 (32 MiB/s in all) | 102 / 102 / 102 ms | 102 / 104 / 104 ms | 4.00 MiB/s |
| none | 110 / 111 / 111 ms | 109 / 114 / 114 ms | |
| 32 (128 MiB/s in all) | 109 / 157 / 157 ms | 106 / 111 / 111 ms | 4.00 MiB/s |

Each figure runs from the API's answer to a start or a release (the ledger's record of the request, which the node's long-poll carries) to the first read that found its outcome recorded; the 8-view rows are the second run, after the test timed from the answer rather than from the request, and every viewer was held to its budget and to at least 80% of it (each counted on its own).

Lease commands took no longer with views streaming: they travel the long-poll, and views the relay channel, a connection of their own. Each view was held to its 4 MiB a second, its rate counted over ten seconds after its first two, which hold its one-second burst. Not measured here: a real guest's engine and a network between the plane and its node, which a real view's frames cross.

## On EC2 nested-virtualisation hosts, and on metal of their CPU (#1030)

Measured on 2026-12-05 in us-west-2, each host quiet (nothing else placed on it) and prepared by the pool-host prelude, with `TestRealFirecrackerRunsABrowserSession` run in its sandbox: one browser golden of 2 vCPU and 4 GiB built from the host's own guest image, then five sessions one after another, each restored, started, driven to a page from the network and destroyed. Chrome 158.0.8127.107; the CPU the Xeon 6975P-C on every host. The pool hosts record ([bare-metal-hosts.md](bare-metal-hosts.md)) has the hosts' probes and their shares.

| Host | The golden built | Launch to a usable CDP endpoint | Of it, the restore | Chrome's start | A page from the network |
|---|---|---|---|---|---|
| `m8id.metal-48xl` | 81.4 s | 5.92 to 6.93 s | 2.35 to 3.01 s | 3.14 to 4.22 s | 275 to 357 ms |
| `m8id.4xlarge`, nested | 22.3 s | 7.06 to 7.43 s | 3.56 to 4.04 s | 3.09 to 3.42 s | 282 to 377 ms |
| `m8id.xlarge`, nested | 77.7 s | 6.54 to 11.96 s (four of five under 9.4 s) | 3.31 to 8.76 s | 2.93 to 5.32 s | not kept |

- **Nested costs about a second, in the restore**, whose page faults cross two hypervisors nested. Chrome's start was no quicker on metal than on a nested host with room, its guest's 2 vCPU starting it either way.
- **The smallest size is the slowest and the least even.** An `m8id.xlarge` offers its guests 3 vCPU, so the session's 2 share the host with its own Ceph and node, and its restore took up to 8.8 s.
- **Against the reference point.** Browser Use publishes 825 ms at p50 and 1.35 s at p99 for a headless browser with no uniqueness barrier. Every session here is headful, verified from a page and started only on a fork proved unique (ADR-042), and each figure is a quiet host's: starting sessions faster on such a host is #1030's second part, measured before and after in its own section here.
