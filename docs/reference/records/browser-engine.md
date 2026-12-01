# The browser engine in the guest

What a real Google Chrome did in a guest-like container, measured on 2026-12-01 for [ADR-042](../decisions/adr-042-browser-engine.md) and #1021, and what the engine's real tests prove on every run of them.

## Where it ran

The shared Linux test host (Ubuntu 24.04, kernel 7.0, 16 vCPU, 32 GiB), in `ubuntu:24.04` containers carrying Google Chrome 158.0.8127.88 (`google-chrome-stable` from Google's repository), `xvfb`, `fonts-dejavu-core`, `sqlite3` and a `billet-browser` system account. Chrome's sandbox needs namespaces Docker's default seccomp and AppArmor profiles refuse ("Failed to move to new namespace ... Operation not permitted", the zygote exiting 82), so the containers ran with both unconfined, the nearest a container comes to a guest. billet's guest kernel is built with `CONFIG_USER_NS`, `CONFIG_PID_NS` and `CONFIG_NET_NS`. **Not measured: Chrome in a real Firecracker guest.** That waits for #976's launch path, and #1022 measures it.

## What Chrome did

| Question | Answer |
|---|---|
| Does Chrome accept `--remote-debugging-pipe` and `--remote-debugging-port=0` at once? | yes: CDP on the pipe and `DevToolsActivePort` naming the port and the browser's path |
| Is the DevTools port loopback only? | a connection to it from the container's own non-loopback address was refused |
| What does it answer a foreign `Host`? | `500 Host header is specified and is not an IP address or localhost` |
| What does `/json/version` name? | `ws://127.0.0.1:<port>/devtools/browser/<id>`, the loopback port |
| What product does `Browser.getVersion` report headless? | `Chrome/158.0.8127.88`, as headful; only the user agent says `HeadlessChrome/158.0.0.0` |
| The headful user agent | `Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36` |
| `navigator.webdriver` | `true` under either debugging switch |
| Is `about:blank` a secure context? | no: `deviceMemory` and `userAgentData` are undefined there, and defined on `http://127.0.0.1:<port>/` |
| How narrow a window does Chrome make? | 500 CSS pixels: asked for 360, headful and headless |
| A headful window as large as its Xvfb screen | one device pixel smaller each way (1920x1080 became 1919x1079) at scale 1, and the same rounded away at 1.25; headless was exact. So a headful window is held to less than its screen, and a compact device's display has a margin round its window |
| A compact page by `Emulation.setDeviceMetricsOverride` and `setTouchEmulationEnabled` | the viewport, screen and scale asked for, `maxTouchPoints` 5, `ontouchstart`, `pointer: coarse` |
| Timezone and languages | `TZ` sets Intl's zone; `--lang` and `--accept-lang=de-DE,de,en` give `navigator.languages` `[de-DE, de, en]` and `Accept-Language: de-DE,de;q=0.9,en;q=0.8` |
| Regions without their language | `navigator.languages` is the list as given, and the header adds each base after its last region: `en-US,fr-FR` is sent as `en-US,en;q=0.9,fr-FR;q=0.8,fr;q=0.7`, and `en-US,en-GB` as `en-US,en-GB;q=0.9,en;q=0.8` |
| The WebGL renderer under SwiftShader | `ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)` |
| `deviceMemory` on a 32 GiB host | 32 |
| Xvfb without `/tmp/.X11-unix` writable | it listens on an abstract socket |
| A screencast on headful Xvfb | 30 JPEG frames in three seconds of a page repainting every 100 ms |
| A binding exposed to an isolated world | no `Runtime.bindingCalled` without `Runtime.enable`; one with it. So the focused field is polled from an isolated world the engine makes, never by a binding |
| Focus events in a window without the display's focus (no window manager) | none reached an isolated world's listener; `document.activeElement` was the focused field |

## What a sign-in leaves in a profile

After signing in to a site on `127.0.0.1`, storing local storage, IndexedDB and a service worker with a CacheStorage entry, and submitting a password form and an address form: the cookies, `TransportSecurity` and `Network Persistent State` are directly under `Default/` on Linux (not under `Default/Network/`); local storage is `Default/Local Storage/leveldb/`; IndexedDB is `Default/IndexedDB/<origin>.indexeddb.leveldb/`; service workers are `Default/Service Worker/{Database,ScriptCache,CacheStorage}/`. Cookies were encrypted `v10`, the basic store's key.

| Without the policy | With it |
|---|---|
| Web Data's `autofill` table held 8 rows: every typed value, the username among them | 0 |
| Web Data's `addresses` table held 0 rows | 0 |
| Login Data's `logins` held 0 rows: Chrome saves a password only when a person accepts its prompt, so this row proves nothing alone | 0 |

| Restored into a new container from only the allowlisted files | Result |
|---|---|
| A cookie with an expiry | signed in, without `Local State` |
| A cookie with none | dropped at the start, as on any restart; kept with `RestoreOnStartup` set to 1, from only `Cookies` and `Preferences` |
| Local storage and IndexedDB | back |
| `sessionStorage` | not back: it belongs to a tab, and restoring its files does not reopen one |
| A service worker without `ScriptCache`, its script's address answering 404 | its registration was dropped |
| A service worker with `ScriptCache`, the same | it ran and controlled its page |
| CacheStorage | empty, as it was not saved |

## What the real tests prove

`internal/guestbrowser/realchrome_test.go`, run in that container as root with `BILLET_TEST_CHROME=/opt/google/chrome/chrome`, all passing on 2026-12-01:

- **The identity is what a page reads.** Headful desktop (scale 1.25), headless desktop, headful compact (scale 2.625, five touch points), and two identities of regions alone (`en-US, fr-FR` and `en-US, en-GB`) each start, are verified by the engine's own page, and then read the same values on the test's own page, whose server was sent the header the engine expects. A launch with a CPU count the guest has not is stopped and refused on `cpus`, and leaves nothing running.
- **A stale stop.** A stop naming a launch already stopped, with a save or without, answers `not_running` while a newer launch runs on and answers.
- **CDP, a screencast and input over the engine's ports.** The node's half starts the engine over its control port; a raw WebSocket through the proxy is answered `Browser.getVersion`; a viewer is sent JPEG frames and the focused field (`input`, `email`, `email`, `username`); text sent on the input port is in the field and text sent on the view port is not; the engine's log does not contain it; the node's half stops it.
- **A pack.** After a sign-in, a password offer and an address offer whose answer the site recorded, Login Data's `logins` and Web Data's `autofill` and `addresses` hold no rows, read before the pack is made; the pack, 29 KB of 34 entries, holds only allowlisted files and no Login Data or Web Data; a second save answers the same pack; and a new engine restores it, signed in with both cookies, local storage and IndexedDB back.
- **On another host.** The same pack, written to a file by one container and restored by a second with another host name, is signed in with its stores back.

The engine's other tests run on every platform in CI, and its vsock listener's on the shared host's loopback transport (`vsock_loopback`).

The pack's listing:

```
Default/
Default/Cookies
Default/IndexedDB/
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/000003.log
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/CURRENT
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/MANIFEST-000001
Default/Local Storage/
Default/Local Storage/leveldb/
Default/Local Storage/leveldb/000003.log
Default/Local Storage/leveldb/CURRENT
Default/Local Storage/leveldb/MANIFEST-000001
Default/Network Persistent State
Default/Preferences
Default/Service Worker/
Default/Service Worker/Database/
Default/Service Worker/Database/000003.log
Default/Service Worker/Database/CURRENT
Default/Service Worker/Database/MANIFEST-000001
Default/Service Worker/ScriptCache/
Default/Service Worker/ScriptCache/2cc80dabc69f58b6_0
Default/Service Worker/ScriptCache/2cc80dabc69f58b6_1
Default/Service Worker/ScriptCache/4cb013792b196a35_0
Default/Service Worker/ScriptCache/ba23d8ecda68de77_0
Default/Service Worker/ScriptCache/ba23d8ecda68de77_1
Default/Service Worker/ScriptCache/f1cdccba37924bda_0
Default/Service Worker/ScriptCache/index
Default/Service Worker/ScriptCache/index-dir/
Default/Service Worker/ScriptCache/index-dir/the-real-index
Default/Session Storage/
Default/Session Storage/000003.log
Default/Session Storage/CURRENT
Default/Session Storage/MANIFEST-000001
Default/TransportSecurity
```

## The image gate on a real root

`check_browser_engine`, as `check-guest-image.sh` carries it, was run on 2026-12-01 against a copy of an `ubuntu:24.04` root with `systemd`, `systemd-resolved` and `udev` installed, the build's unit and account, its masks (`getty@tty1`, `serial-getty@ttyS0`, `systemd-resolved-monitor` linked to `/dev/null`) and the gate's own minimal `/dev`, as root in a container on the shared host. It passed. Ubuntu's package also masks `systemd-gpt-auto-generator` with a link to `/dev/null` in `/etc/systemd/system-generators`, and no link under `/etc/systemd`, `/usr/lib/systemd`, `/etc/udev` or `/usr/lib/udev` led into `/run`, `/tmp`, `/var/tmp`, `/proc`, `/sys` or `/dev` but to `/dev/null`. The gate as it stood one review round earlier, which judged every name a link resolves through without excepting `/dev/null`, a character device every account may write, refused the same root: every image the build publishes would have failed it.

## On a billet image

The gate above was run on a plain `ubuntu:24.04` root, never a billet image, and a billet image differs where it matters: it keeps GitHub's modes, `/opt` at 0777 and, after the completer installs `google-chrome`, `/opt/google` and everything in it at 0777, Chrome's program among it. On such an image every start answered `internal`, the engine's check of Chrome's path refusing it (ubuntu-01, 2026-12-01, #1022). A fork that starts a browser now has Chrome's path taken first (`billet guest browser harden`), and a session on that image started Chrome with the image's modes otherwise left as they were: [browser sessions](browser-sessions.md).

## Not established

- That no browser process exists in a golden, read from a real golden: one carrying the engine has been captured, and its forks started Chrome only once released and hardened ([browser sessions](browser-sessions.md)), but what ran in that golden at its capture was not listed.
