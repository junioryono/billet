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

Not measured here: a CDP client that is not the test's own (Playwright drives one through the edge in #1022's last part), the live view over the bulk channel in a real guest, and the start time at a quiet node over many runs.

## What a node can start in a minute

A node takes a session's start on its serial command loop: only a job's launch and a destroy run beside it, and a session's start holds the loop through the restore, the uniqueness barrier and the engine's start, 6.9 s to 10.2 s in the runs above. So one node starts at most about one session every 7 to 10 seconds, whatever its capacity, and any other workspace command queued behind a start waits too (#1132, the next browser item after #1022).

## What it found first

**No billet image could start Chrome.** Every start answered `internal`: the engine refuses a Chrome whose path passes a directory another account may write unless it is sticky, and a billet image keeps GitHub's modes, `/opt` at 0777 from the template's `configure-system.sh` and `/opt/google` at 0777 recursively from the completer, which applies the template's `chmod -R 777` to everything under `/opt` after it installs `google-chrome` (#584). Chrome's program itself was 0777. #1021's gate had been measured on a plain `ubuntu:24.04` root, never a billet image. A fork that starts a browser now has its agent run `billet guest browser harden`, as root and waited for, before it starts the engine and before anything of its owner's runs: each directory above Chrome's own that another account may write is made sticky, and Chrome's directory and everything in it loses group and other write, all by descriptor; the engine's check is unchanged. Images keep their parity for jobs ([ADR-042](../decisions/adr-042-browser-engine.md)).

**Over vsock, the CDP proxy ended every WebSocket it had just upgraded.** The upgrade answered 101 and the connection then read its end. The engine's vsock connection is an `*os.File`, whose errors are `*fs.PathError`; `net/http` tells the read it wakes on purpose, when a handler hijacks the connection, only by an error that is a `net.Error`, asserted on the error itself. So the server took that wake for a client gone, cancelled the request, and `httputil.ReverseProxy` closed the upgraded connection. Over TCP, where the container tests ran, the error is a `*net.OpError`. The connection now answers its errors as a socket does; `TestAWebSocketIsCarriedOverTheVsockListener` reproduces it on the shared host's vsock loopback, and failed before the change.

**A golden build was refused under load more often than not.** Eight builds in ten answered `the guest cannot be a golden (services)` at a load average near 30. Read from the builder's own disk, the hold's barrier had logged `could not stop what starts a service on demand: stop snapd.socket: ... signal: killed`: its stop of snapd's socket outran its bound while snapd was starting. It is #938's barrier, not this change, and is tracked in #1110; the measurement's clone masked snapd, which a browser golden does not use.
