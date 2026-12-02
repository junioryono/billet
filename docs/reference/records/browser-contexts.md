# Browser contexts

What a browser context's save and restore did in real Firecracker guests, measured for #1023 on 2026-12-02. The decision is [ADR-046](../decisions/adr-046-browser-contexts.md); the sessions it builds on are [the browser sessions record](browser-sessions.md)'s.

## Where it ran

The reference deployment's Firecracker node, `ubuntu-01` (Firecracker v1.16.1, guest kernel 6.1.155, Ceph 20.2.0 client), beside its production guests, at a load average of 47 to 58. The guest image was #1022's measurement image, `irr-1022-browser2@g6` (a clone of the production generation carrying the licensed `google-chrome` component, #1022's guest billet and agent, the engine's unit and its `billet-browser` account, snapd masked), read and never written. The sessions' namespaces took their addresses from `10.222.64.0/18`, a range production does not configure. The test ran in process and attached and detached its own guests only, never reconciling, sweeping or listing another's; production's node log never named the test's instances, and the chains its nftables ruleset gained and lost while the test ran were those of production jobs its own node launched and destroyed meanwhile.

`TestRealFirecrackerKeepsASignInAcrossSessions` (`internal/provider/firecracker/realcontext_linux_test.go`) builds a browser golden from that image and captures it, then restores two sessions from it, one after the other. The first starts its browser learning the guest's own fields with a chosen `fr-FR` locale and `Europe/Paris` time zone, loads `https://example.com/` through its own namespace, signs in to it as a site's sign-in leaves state (a persistent, secure cookie and a `localStorage` entry, each holding a random token), and is stopped by the engine with a save, whose pack is what a node spools and the control plane seals. The second is a fork of its own, started from that pack with the first's whole verified identity and learning nothing, as a context's pinned session is; it loads the page again.

## What it measured

| | Run 1 | Run 2 |
|---|---|---|
| The golden built and captured | about 28 s | about 37 s |
| The first session restored, proved unique and released | 3.8 s | 4.9 s |
| Its profile saved by the engine (Chrome stopped, the allowlist packed) | 0.31 s | 0.38 s |
| The pack | 28,852 bytes | 28,871 bytes |
| The second session restored, proved unique and released | 3.7 s | 4.3 s |
| Its browser started from the pack with the pinned identity, and verified | 3.0 s | 6.8 s |
| The whole test | 44.6 s | 76.0 s |

In both runs the second session's page held the first's cookie and its `localStorage` entry, each with the first's token, and read `fr-FR` and `Europe/Paris`. The second run, after review, also read the user agent and the WebGL renderer from the second session's own page and found the ones the first learned; the first run had compared what the engine answered a start that learns nothing, which is what the start sent. A pack of a profile with one site's sign-in is tens of kilobytes, well under the engine's 256 MiB bound; a profile that has browsed for a long time carries more, bounded by the engine's allowlist, which keeps no cache.

## What the first run did to the host, and what changed

The first run removed two tables that were not its own: the host's workspace tables, `inet billet_workspace` and `ip billet_workspace_nat`, which another session's earlier workspace test had left with its own range in them and no workspace running behind them. A browser session's restore makes those tables again for the restoring provider's range, and the real tests' cleanup then removed them whenever no workspace veth was left, whoever had made them. Its report missed it at first, read from the first 40 lines of a 114-line ruleset diff; once read whole, the tables were put back from that session's own snapshot and compared line for line. The cleanup is now `keepWorkspaceTables`: a real test skips on a host where a workspace runs, each table is listed with its counters when the test begins and put back exactly as it stood when it ends, and only a table the test made is removed, its absence read from the table inventory; `TestAHostsWorkspaceTablesAreKeptAsTheyStood` proves it as root in a network namespace of its own, and fails with the restore skipped. The context test also skips on a host where a workspace veth is up, since a restore would make a running workspace's host rules again for the test's range alone. The second run's two workspace tables were byte-identical before and after it, and its 168-line ruleset diff, read whole, held only the chains of production jobs its node launched and destroyed meanwhile.

## What the rest of the path is proved by

The control plane's half (the pull over the node's relay channel, the streamed seal under the context's data key, the store's write and read-back, the verification before a version is ready, the push before the next start on another node) is exercised by the end-to-end suite (`internal/e2e/browsercontexts_test.go`) through the real plane, wire and node runtime with two simulated nodes, a session saved on one and restored on the other; the streamed seal's own tests are `internal/sealing/stream_test.go`, and the store's are `internal/contextstore`'s, against a fake S3 and a real directory.

Not measured here: the whole path on real hosts (a controller, a store and two Firecracker nodes, which billet's test environment does not run beside production, since a second node process would remove production's guests' egress rules), a bucket in a real AWS account, a sign-in to a site that binds its session to more than a cookie and storage, and a large profile's save and push times.
