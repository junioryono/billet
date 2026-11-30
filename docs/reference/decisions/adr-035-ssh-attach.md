# ADR-035: Attaching to a job over SSH as the user who triggered it

Accepted, 2026-11-30. Issue #744.

## Context

[ADR-032](adr-032-job-attach.md) gave an operator a terminal in a job's VM: `billet jobs attach` on the control plane's host, through the controller's peer-checked operator socket, then a stream the node dials back, then the guest's terminal server on vsock. Nothing listens on a network, so the person who pushed the commit that failed, usually the one who wants to look, cannot reach it without a shell on the control plane's host. #533 asked for that person to reach the job's VM with the SSH key their GitHub account already lists, so billet keeps no accounts of its own for it.

## Decision

**A public SSH listener on the controller, off unless configured.** `server.ssh_gateway` names where it listens and the address users dial. Only the controller serves it, beside the operator socket, so it follows the controller across a failover; a standby serves nothing. Nodes stay outbound-only ([ADR-017](adr-017-workspaces.md) lists it among the control plane's public endpoints): the gateway reaches a guest through the same stream the operator's attach uses, which the node dials back. A tier offers it only with `debug.ssh`, which needs `debug.attach` and so a trusted Linux Firecracker tier.

**The user names the lease.** The SSH user name is the job's lease, which the job's log prints: `ssh -p <port> <lease>@<host>`. A name that is not a lease's shape is refused before anything is read.

**Who may attach is read from GitHub's record of the run, every step of it.**
1. The lease is in the ledger, on a tier that sets `debug.ssh`, held by a node, in a phase that may hold a VM.
2. The job that started on it: its run is the one GitHub's JobStarted named, never the run whose assignment bought the lease, because a pooled runner may be given another run's job.
3. The attempt that job ran in: the ledger's, which the queue-time sweep records, or GitHub's record of the job the ledger names (`GET /repos/{o}/{r}/actions/jobs/{id}`), one read whatever the size of its run, which settles a job a re-run carried forward to the attempt it really ran in. A job whose record puts it in another run or on another runner is refused, and one with no runner yet is could-not-tell.
4. That attempt's record (`GET /repos/{o}/{r}/actions/runs/{id}/attempts/{n}`): its `triggering_actor`, never the run's record, which is its latest attempt, so somebody re-running a failed job would otherwise be handed the VM an earlier attempt left held.
5. The run's head repository is its repository, so a fork's pull request is never admitted.
6. The triggering actor is a person (`type: User`), not an App's account.
7. That person has write access to the repository now (`GET /repos/{o}/{r}/collaborators/{login}/permission`: `admin` or `write`, which is how GitHub's legacy field spells maintain). `pull_request_target`, `issue_comment` and `workflow_run` run the base repository's code for whoever triggered them, so "not a fork" alone would hand an outside contributor a terminal on a trusted tier.
8. The key the client proves is one the person lists at `github.com/<login>.keys`.

Every step that cannot tell refuses, and the gateway's log says which it was. Every request and channel the SSH library hands the gateway is read until the connection ends, whatever it decided: the library hands them over by a blocking send into a buffer of sixteen, and a send nothing reads would keep the connection's goroutines, and a stopping controller, waiting for good. The one queue the gateway cannot reach is a channel whose acceptance failed: x/crypto v0.57.0 marks it established before it writes the confirmation and hands back nothing when that write fails, so requests a client pipelined to it then have no reader; only a client that has stopped reading its own connection can make that write fail. A refusal sent while a shell's answer is owed waits for it, since a channel's replies name no request and a client reads them in the order it asked.

**What a stranger can make the gateway read is bounded, because the steps are split at the proof.** Steps 1 to 6 and the keys page are asked for every key a client offers, before it proves it holds any, and lease ids are printed in job logs a public repository shows anyone, so a stranger can make them asked as often as they like. So they read only:
- the ledger, afresh each time, which costs nothing billet spends elsewhere, and whose answers are never kept, so names nobody holds cannot push out the answers that did read GitHub;
- the run attempt, once for the lease's life, since the attempt a job ran in never changes (kept an hour, and a minute when it could not tell, since while GitHub fails each ask may be several REST reads), with room for 65,536 so that one is never pushed out while it holds by a stranger naming more running leases in turn than a smaller cache would keep;
- the account's keys page, which is GitHub's web host and draws nothing from the installation's budget (kept a minute).

Step 7, the permission, is a REST read of the installation's budget, and is asked only once a client has proved it holds a listed key, in the callback that runs after the signature verified; it is kept a minute. Nothing is read while the installation is down to the reserve scheduling needs. The App needs `actions: read` and `metadata: read`, both measured ([record](../records/ssh-attach.md)); a target with an SSH tier is asked for `actions: read`, which `github-app create` requests by default.

**The identity is the proved key's.** The key callback runs for every key a client offers before it proves any; the identity it decides travels only in the `Permissions` the SSH library returns for the key the client then signs with, and the callback that runs after the signature refuses permissions naming any other key. Nothing about a connection's identity is held anywhere else.

**A terminal and nothing else.** A session's `pty-req`, `window-change` and `shell` are served; `exec`, subsystems (sftp), environment variables, X11, agent forwarding and every port forward are refused. One terminal a connection.

**The gateway is an end of the frames, as `billet jobs attach` is.** It speaks `internal/relay`'s frames to the guest's server, so it is the one part of the control plane's process that reads a frame: a data frame's bytes go to the user's channel unread and unlogged, and only an exit frame decides anything. The plane and the node in between still carry the stream unread. Nothing the guest or the client sent is quoted into a log or an error.

**A hold is ended by the same rule.** Terminals of both kinds count in one book: a hold on a failed job's VM ends early only when a shell has exited and the last terminal of either kind has closed. A dropped connection ends nothing. A terminal is counted before its guest is reached, and counted out again if it is not, so a hold cannot end between the guest opening and the count; the operator's attach now counts the same way.

**Bounds, and the audit line.** Connections still in their handshake are bounded at four from one source and 64 in all, a source being an IPv4 address or an IPv6 /64 (a link-local peer's zone set aside), since one host is commonly given a whole /64; past 32 a new one is closed at random with a chance that rises to certainty at 64, as OpenSSH's `MaxStartups` does. That keeps one source to a few slots and makes holding many slots cost many sources; a stranger with 16 sources can still hold all 64, which no bound on handshakes alone prevents. Behind a load balancer or NAT that does not keep the client's address, every user is one source, and four handshakes at once are all they get. A connection has ten seconds to finish the key exchange and offer a key for a name with a lease's shape, then thirty for the handshake with its reads and the shell request, so offering a key under any other name buys a stranger no time; reaching the guest has 45 of its own, and the shell's answer and any notice after it a second, so a client that stops reading cannot hold a slot while nothing watches it. Once the terminal is open its writes have no deadline, as any SSH server's: a client that withholds its window keeps its terminal until the next recheck refuses it or its connection drops, and while it does the guest's exit is not read either. A failed accept is retried after a pause rather than stopping the gateway. Authenticated connections are bounded across the gateway (`max_sessions`, default 32) and terminals per VM (four), beneath the plane's eight streams a node. An open terminal's admission is asked again every five minutes, and revoked access, a removed key or an answer that cannot tell ends it: the notice to the client waits a second at most, and the terminal's end gives the connection a second, reads and writes alike, closes the channel, and closes the connection, since a client that stops taking its window, acknowledging a close, reading its socket or finishing a key exchange would otherwise keep a blocked write, and the terminal, open. A write held back during a key exchange waits on the library's condition, which only a failed read wakes, so a deadline on the writes alone would not end it. A connection turned away at its handshake is logged with its reason, twenty a minute, and how many more there were once the minute is over, since a stranger can make one a millisecond. Each terminal's opening is logged with the lease, node, tier, GitHub login and id, the key's fingerprint and the remote address, and its end with its duration and whether its shell exited.

**The host key is the controller's, and the log names it.** The gateway reads `server.ssh_gateway.host_key`, or makes an ed25519 key once under `identity_dir`. Every job on an SSH tier is told the gateway's host and port and the key's SHA256 fingerprint (wire 53), and its job-started hook prints the command and the fingerprint into the job's log, so a user checks the key their client is shown against a line GitHub authenticated.

## Rejected

- **A separate gateway process.** It would run as the control plane's service account, because the operator socket admits only root or that account, so it would isolate nothing from the App key or the ledger, and would add a unit, a hop and its own failover for no boundary.
- **A listener on the node or in the guest.** The one property the node wire was built to avoid ([ADR-032](adr-032-job-attach.md), [ADR-017](adr-017-workspaces.md)).
- **Passwords, keyboard-interactive or billet's own accounts.** A key GitHub lists is the identity GitHub already proves for this person.
- **The run's actor, or "not a fork" alone.** The run's record is its latest attempt, and the events above admit people who cannot push.
- **`GET /users/{login}/keys`.** It answers the same keys and draws on the installation's budget; the keys page needs no token.
- **Carrying the host key in the identity store with the node-wire authority.** The store's document is the authority's closed allowlist, under its rotation's state machine, and a loopback deployment has no authority at all. An operator who wants one key across controllers names one file on each; a failover to a controller with another key is refused by the user's client, and the job's log names the key to expect.
- **`exec` and forwarding.** Each is another way through the gateway that is not a terminal, and none is what anybody asked for.

## Consequences

- A gateway is a public listener on the control plane, which its firewall must admit; it serves only the authenticated terminal above.
- An image older than this prints the operator's way in and not the user's, and so does a guest on a node older than wire 53; the gateway works the same either way.
- A login renamed between the attempt's read and the keys' read is answered for the new holder of the name; the window is the length of one admission.
- What passes through a terminal is the guest's, as it is for an operator.
