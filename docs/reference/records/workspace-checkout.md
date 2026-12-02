# A workspace's checkout

What reading a workspace's checkout and carrying out a removal on it did for real, measured for [#1039](https://github.com/billet-dev/billet/issues/1039) on 2026-12-01 and 2026-12-02, and what the bounds in `internal/guestcheckout` were sized from. The decision is [ADR-041](../decisions/adr-041-workspaces-for-their-owners.md)'s "A removal never loses work silently".

## git under a frozen ext4

On the shared Linux test host (Ubuntu 24.04, git 2.43.0, Linux 7.0), as root in a mount namespace of its own, a 64 MiB loop-mounted ext4 holding a pushed repository owned by `nobody` was frozen with `FIFREEZE`, and the report run under the freeze as the checkout's owner, with optional locks off:

- `git status --porcelain=v1 -z --untracked-files=all` and `git log --all --not --remotes=origin` completed in about 30 ms and left the index unchanged: nothing a report runs writes to the checkout, so a freeze does not hold a report up.
- A write to the frozen filesystem from another process blocked in uninterruptible sleep, and SIGTERM did not end it; it landed once the filesystem was thawed. This is why the service lets go of a freeze at its bound on a timer of its own, never by ending what it ran, and why it closes the connection before every thaw.
- Every `-z` output the reporter reads NUL-terminates its records, including the last, which the reader requires (git 2.51 on the development Mac, the same day).

`internal/guestcheckout`'s `serve_linux_test.go` holds these against a real loop-mounted ext4 when `BILLET_TEST_LOOP_EXT4=1` asks, run as root under `unshare -m`. On 2026-12-02 its tests passed: a frozen checkout holds every write and still reports; only a filesystem's root is frozen, never a directory of it bind-mounted elsewhere or a checkout with a filesystem mounted inside it; the service holds a real freeze until its asker lets go; a start lets go of a freeze its last run left, and waits out the bound that run recorded; and git is run as the checkout's owner, root never.

## A removal on a real Firecracker host

`TestRealFirecrackerRemovalIsBoundToItsCheckout` (`internal/e2e/realcheckout_linux_test.go`) ran on the reference deployment's Firecracker node, `ubuntu-01` (Firecracker v1.16.1, guest kernel 6.1.155, Ceph 20.2.0 client), on 2026-12-02. Its image was a clone of the production generation `ubuntu-2404-x64@g20261117014811` with this branch's guest billet, agent and workspace units added, published as a generation of its own. It ran three times that day: on `g20261202034453` and `g20261202042936` after the first and second reviews, and on `g20261202063633` after the fourth review's first fixes. It builds a golden through the plane, creates a workspace from it, and in the guest's terminal, as the workspace's owner, makes a repository in the checkout with a network remote, which the guest cannot reach, so a push is recorded as a fetch after it would record it (`git update-ref refs/remotes/origin/main`), then a commit not pushed and a file not committed.

| Step | What happened |
|---|---|
| The read, over the relay | answered `unsaved`, naming `notes.txt` and the commit not pushed, in 10 to 14 ms |
| A guarded removal | refused when carried out, as the guest under its freeze reported the work again; the workspace ran on, and a write to the checkout landed afterwards |
| The same with the guest's checkout service stopped | refused as could-not-tell; the workspace ran on |
| The same once the work was pushed | carried out: the VMM's pause was confirmed by its own account 102 to 111 ms after the freeze was asked, and it was gone 0.67 to 2.69 s after it; the workspace destroyed on the node's proof 1.66 to 4.48 s after the request |

The bounds are sized from these: a report under a freeze takes tens of milliseconds and a pause a tenth of a second, against `guestcheckout.StopWithin` of 15 s, by which the node must have paused the VMM, and `FreezeBound` of 20 s, at which the guest lets go on its own. The baseline, `TestRealFirecrackerWorkspaceLivesUntilItsOwnerDestroysIt`, passed on the same image in the same session.

## What the measurement found wrong

A golden build on the first image never published, and the test waited out its five minutes saying nothing: its snapshot was named `g1`, and the Ceph store refuses a generation whose name is not `g<UTC time>`, so the builder was refused at its launch. The real workspace test now logs a golden's state and its builder's phase and detail while it waits, and fails at once on a failed golden. A removal's real test first pushed to a remote that is a path in the guest, which the reporter rightly counts as no remote, so a pushed checkout was still unsaved. It then pushed through a local push URL under a network URL, which the second review found counted as pushed though the only copy was in the guest; the reporter now counts a remote only when its push URLs reach a network too, and the test records its pushes in the tracking ref.

## What is not proven here

The last run's code proved the VMM running before its pause, asked which VMM answers before a resume, and held one removal of each compute at a time on its node; none of their refusals was made to happen on a real VMM, which the provider's harness tests do. The fourth review's last fixes (a reset connection held to the bound, a pending record, a start that thaws only a freeze it recorded, mountinfo split on its own separator, `core.gitProxy` and a linked `.git/config` refused) came after it, and are proved on a real loop-mounted ext4 and in the harness; the run is repeated on main's code under [#1205](https://github.com/billet-dev/billet/issues/1205).

The pause's proof against a guest that lets go of its freeze between its answer and the pause is held by the Firecracker provider's tests and the guest service's, not by a real guest made to do it. A workspace on a node older than wire 69, and a golden whose image predates the checkout service, are each refused as could-not-tell by tests, not here.
