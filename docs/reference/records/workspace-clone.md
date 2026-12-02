# A new workspace's clone

What a create's clone of its repository did on a real Firecracker host ([#1150](https://github.com/billet-dev/billet/issues/1150)): the guest cloning the workspace's repository into its checkout at the ref its owner named, before anything of the owner's runs, and the control plane recording what the guest said became of it.

## 2026-12-02, the reference node (ubuntu-01)

**The host.** Firecracker v1.16.1, guest kernel `vmlinux-6.1.155-81f353455260`, the site's Ceph pools, the workspace network `10.224.0.0/18` behind the host's bridge.

**The golden.** A clone of the production guest generation `ubuntu-2404-x64@g20261117014811`, carrying this branch's guest billet (barrier revision 3) and agent and its workspace units (the clone's status service among them), snapd masked. It was built through the control plane and captured as any workspace's golden is.

**The run.** `TestRealFirecrackerWorkspaceClonesItsRepository` (`internal/e2e`), with `BILLET_TEST_CLONE_REPOSITORY=octocat/Hello-World` and `BILLET_TEST_CLONE_REF=test`. The repository is public, so the stand-in token the stack mints, which the clone rides beside, reached the guest and was never asked for by GitHub. It created two workspaces from the golden, through the controller, over the node wire:

| Workspace | Ref | What the ledger recorded | What the guest said |
|---|---|---|---|
| `s0-cloned` | `test` | `cloned` | cloned at `b3cbd5bbd7e81436d2eee04537ea2b4c0cad4cdf`, the commit `git ls-remote` named the branch's head from the host |
| `s0-missing` | `s0-no-such-branch` | `refused`, `ref_not_found`, the workspace `running` | refused, `ref_not_found` |

- **Timing.** In the first run (06:29 UTC), both clones were settled 12 s after the creates, the restores and the guests' barriers included, and the whole run, from golden build and capture to both workspaces destroyed and discarded, took 36 s. The run of the reviewed change (08:13 UTC) recorded the same outcomes, settled 16 s after the creates, in 53 s overall, and so did the run of the final change (10:10 UTC, every git command but the clone and its fetch offline), settled 14 s after the creates, in 54 s.
- **The removal of a refused clone's staging crosses no mount.** `TestARemovalNeverReachesThroughABindMount` (`internal/guestclone`, root only) passed on the same host at 08:15 UTC and again at 10:11 UTC. A directory of the same filesystem was bound inside the staging directory, and the removal stopped at it with `EXDEV`, removed the entry beside it and left the bound directory's file in place.
- **The refusal as shown:** "not cloned (the guest reports: the ref is not in the repository); clone octocat/Hello-World@s0-no-such-branch by hand once it is".

**What it does not show.** A private repository was not cloned here. The token's path (git asking billet's credential helper, the token reaching the server and nothing under `.git`) is proved against real git and a server that demands the token, in `internal/guestclone`'s tests.
