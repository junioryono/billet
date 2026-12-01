# ADR-040: A browser engine in the guest

Accepted, 2026-12-01. Issue #1021.

## Context

Every browser feature billet plans runs the same thing inside a guest: a Chrome that an application or an agent drives over CDP, that a person can watch and take over, and whose state can be saved and restored. Application browser sessions (#1022) start one from a saved context (#1023) and give an application's end user a live view (#1026); workspace browser sessions (#1019) give a workspace's agent one; a stealth module (#1033, `ee/`) may change what it presents. This record is the engine they share, `billet guest browser serve`. The lease kind, the node's provider, the relay's stream kinds and the edge are theirs.

## Decision

**One engine, in a unit of its own, reached only over vsock.** `internal/guestbrowser` is a leaf holding both halves of what the node speaks to it, as `internal/guesthold` does. It listens on four vsock ports beside the terminal's 5151 and the hold's 5152, which a node reaches through the VMM's socket and nothing on any network can:

| Port | What | Who |
|---|---|---|
| 5153 | control: start from an identity and an optional profile pack, stop with or without a pack, status | the node, by its commands; never a stream kind |
| 5154 | CDP: HTTP and WebSocket bytes, proxied to Chrome's DevTools endpoint | the relay's `browser-cdp` stream (interactive) |
| 5155 | live view: the screencast, the focused field and the pages, nothing in | the relay's `browser-view` stream (bulk) |
| 5156 | the same view taking input, one holder at a time | the relay's `browser-input` stream (bulk) |

The relay of #511 joins a stream to the guest's connection byte for byte and reads none of it, so a view that may not type is a view opened on 5155, and the guest, not the stream, enforces that; the plane grants a view token `browser-view` alone. The three kinds, their wire version and the node's bulk channel arrive with the first caller (#1022), on #511's closed vocabulary, where an older node refuses an unknown kind.

**Chrome starts only on a fork made unique.** A userspace random seed captured before a snapshot returns the same value in every fork ([ADR-017](adr-017-workspaces.md), measured), so no browser runs in a golden. The image's unit is wanted by nothing (the gate refuses an image where anything wants it), the agent starts it only after the hold and its barrier (#938) and only where the node asks, and the engine itself refuses a start, before it reads a pack or runs anything, unless `/run/billet/unique` is a regular file root owns: the hold writes it on a fork that passed the barrier, before it answers "released". Could-not-tell is a refusal. A browser is started per run from a golden that carries the binary: the licensed `google-chrome` component, which a deployment that accepts it installs (#584).

**The identity is applied exactly, verified from a page, and never emulated.** The caller supplies it and a context pins it (#1023): the Chrome build, the user agent, the locale and `Accept-Language`, the timezone, the screen and the window, the scale, the device class, the mode, software rendering, the CPU count, the memory, the WebGL renderer and a digest of the guest's fonts. The engine applies what it can by Chrome's own switches and environment, and before a start answers it reads every value back from a page of its own on the guest's loopback (a secure context, where `deviceMemory` is defined, which `about:blank` is not) and stops a launch that differs, naming the field and never the value. What the guest decides (its CPUs, its memory, its renderer, its fonts) is verified and never overridden; a mismatch means the golden or the VM's shape is not the one the context was pinned on.

- **The user agent is Chrome's own, never set.** The default mode is headful, on a virtual display, so the honest user agent is `Chrome/<version>`; headless reports `HeadlessChrome/<version>`, as Chrome does, and stays an option a context pins. Only the stealth hook may change a reported value.
- **The display is Xvfb**, started for each launch as the browser's account, on a display it chooses (`-displayfd`), without TCP, and admitting only the holder of a cookie in a file the account alone reads: without `/tmp/.X11-unix` it listens on an abstract socket, which any process in the guest can reach.
- **The compact device class** is the same honest user agent with a narrow responsive viewport, touch and a scale. Chrome makes no window narrower than 500 CSS pixels, so a compact page's viewport, screen, scale and touch are its emulation, applied to every page before it runs. Applying a device class is not emulating the hardware: the CPU count, the memory and the renderer are still the guest's.
- **Rendering is SwiftShader**, `--use-angle=swiftshader --enable-unsafe-swiftshader`, since a guest has no GPU. Chrome's documentation calls SwiftShader a risk for untrusted content because its JIT runs in the GPU process; here the VM is the boundary, as it is for everything else in the guest, and the sandbox stays on.
- **Never `--no-sandbox`.** Chrome runs as an account of its own that is not root (`billet-browser`), with its setuid sandbox.

**One hook for the stealth module, and no stealth in the engine.** A `LaunchHook` adds Chrome switches, environment and scripts that run in every page's main world. It may not name what the engine's guarantees rest on: the profile and its encryption, where CDP listens and who may reach it, the sandbox, the identity's own switches, rendering. The Apache build has no hook.

**CDP is Chrome's own, through the engine.** Chrome serves DevTools on a random port bound to the guest's loopback (a connection from any other address was refused, measured), and the engine proxies 5154 to its browser and page WebSocket endpoints and nothing else, refusing a request with an `Origin` and rewriting `Host` to the loopback address Chrome requires. Chrome's `/json` routes are not served, since their answers name the loopback port. Any process in the guest can reach that port: the VM is the boundary, and a workspace's agent is meant to drive its browser locally (#1019). The engine's own control is a second connection, `--remote-debugging-pipe`, which Chrome accepts beside the port and closes itself with: an engine that dies takes its browser with it.

**The live view is the engine's own frames.** One screencast runs, on the page being watched, while anyone watches; every viewer is sent the latest frame, so one that cannot keep up misses frames rather than holding the others back. The page watched is the one in front, which the engine brings there, since a tab behind another draws nothing. The focused field's tag, type, `inputmode` and `autocomplete` are read four times a second in an isolated world of the engine's own, which the page's scripts cannot reach, and held to the HTML standard's vocabularies, so a viewer can offer a native input of the same kind (#1026); a field's value is never read. A binding would have needed `Runtime.enable`, which floods the engine's pipe with what pages log and is a tell a page can detect, so the engine never enables the Runtime domain.

**A profile is packed by allowlist.** Saved: `Cookies`, `Local Storage`, `IndexedDB`, `Session Storage`, the service workers' `Database` and `ScriptCache`, `Preferences`, `TransportSecurity` and `Network Persistent State`, each by the path Chrome keeps it at. Never saved: `Login Data`, `Web Data`, history, every cache, CacheStorage, a database's lock and log, and anything a later Chrome adds that is not listed. `ScriptCache` is a registration's scripts: restored without it, an offline registration was dropped (measured). A pack is taken only after Chrome closed cleanly, since a database mid-write is not a profile, and is answered again to a node that lost it. Restoring refuses anything a pack would not hold: a name that is not clean and relative, one off the list, a link, a device, a duplicate, bytes after the stream, and a size past the bounds, unpacking through an `os.Root`.

- **Nothing is stored to begin with.** The engine installs Chrome's mandatory policy before every launch: `PasswordManagerEnabled`, `AutofillAddressEnabled` and `AutofillCreditCardEnabled` off. Without it, one submitted form put eight typed values in Web Data's autofill table; with it, none (measured).
- **A session cookie survives a restore.** The policy also sets `RestoreOnStartup` to continue where it left off, which keeps a cookie with no expiry across a restored profile, as a person's Chrome keeps it across a restart: without it, a sign-in held by such a cookie did not survive a pack (measured).
- **A restored cookie store decrypts on any host.** Chrome runs with `--password-store=basic`, and a pack restored on another host without `Local State` was signed in (measured).

**Nothing a page shows or a person types is logged.** Input is relayed, never recorded, and the engine's log carries fixed words only; Chrome's and Xvfb's output goes nowhere. What the guest says decides nothing but itself: the node's half reads a closed vocabulary of refusals, maps anything else to one error, and never quotes the guest. Recording is a separate opt-in that this engine does not offer.

## Rejected

- **One CDP connection, multiplexed by the engine** for every client, so nothing in the guest listens. It would rewrite every message id and route every event, and an automation library's own auto-attach would meet sessions it did not ask for. Chrome serves several clients itself.
- **Headless by default.** Its user agent says `HeadlessChrome`, and replacing that is stealth, which is `ee/`'s.
- **Emulating the guest's hardware** (CPUs, memory, renderer, fonts) to match a context. It changes what a page reads away from the machine that runs it, which is stealth; a context pins the golden and the VM's shape instead.
- **A denylist of what not to pack.** Anything a later Chrome adds would be saved, Login Data's next name among it.
- **A focus reporter calling a binding**, which reports nothing without `Runtime.enable`.
- **`--no-sandbox`**, which a container often needs and a VM does not.

## Consequences

- An image built after this carries the unit and its account; an older image has no engine, which a start says as a refusal to connect.
- Starting a session takes a Chrome start and one verification page: about two seconds in the measurements, all of it on the guest.
- A context pinned on one golden needs its fonts, CPUs, memory and renderer from the next; a golden that changes them changes every context's identity, which #1023's forward-only upgrade covers.
- Live view frames are JPEG at quality 70 and at most 1920 pixels a side; #1026 may give a viewer a budget of its own.
- One browser runs per engine; #1019 may widen that to several sessions in a workspace.

The measurements are in [the browser engine record](../records/browser-engine.md). Prior art, read 2026-12-01: Steel's profiles and stay-signed-in model and Browserbase's contexts and live view, cited in [upstream references](../upstream-references.md); billet's own design and implementation, nothing copied.
