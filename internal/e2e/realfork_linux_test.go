package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A FORK ON A REAL FIRECRACKER HOST HOLDS ITS SOURCE'S CHECKOUT, ON A BRANCH OF ITS OWN
// (#1150, #515), through the control plane: a source whose checkout holds a commit, a
// change not committed, a file not tracked and a push configured at its remote, all
// made by its owner while it runs, is forked; the fork's checkout holds every one of
// them, on the branch it asked for, with nothing configured to push at the source; and
// neither sees what the other writes after. The view the copy was made from, the
// source's snapshot and the fork's clone of it, is gone once the fork is running.
//
// It skips wherever requireRealWorkspaceHost does. Its golden generation's image must carry
// this branch's billet and agent (the copy, its status service and the checkout's hold),
// and every image, volume, jail and snapshot it makes is named for it and removed.
func TestRealFirecrackerForkHoldsItsSourcesCheckout(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	var (
		current  provider.Provider
		computes []string
		volumes  []string
		golden   workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, compute := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(compute)); err != nil {
					t.Logf("cleanup: destroy a workspace's VMM: %v", err)
				}
			}

			// A FORK'S CLONE OF ITS VIEW, which its teardown removes, removed by its exact
			// name if that teardown did not run.
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+ceph.ForkViewPrefix+compute)
			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		for _, volume := range volumes {
			env.tidy(t, ctx, "snap", "purge", env.ceph.CachePool+"/"+volume)
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
			}
		}))
	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	source, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "s0-source",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	computes, volumes = append(computes, source.CurrentCompute), append(volumes, source.Volume)

	waitUntilWithin(t, 3*time.Minute, "workspace "+source.ID+" to run", func() bool {
		return workspaceIn(t, s, source.ID).State == workspace.StateRunning
	})

	// THE SOURCE'S CLONE IS SETTLED FIRST, whatever became of it (this repository is not on
	// GitHub), so its checkout is its owner's to fill.
	waitUntilWithin(t, 5*time.Minute, "workspace "+source.ID+"'s clone to be settled", func() bool {
		return workspaceIn(t, s, source.ID).Clone != workspace.ClonePending
	})

	// WORK THAT IS NOWHERE ELSE, made by its owner in their checkout while it runs, and a
	// push and a branch's upstream aimed at the source's remote.
	src := openGuestShell(t, s, source.CurrentCompute)
	src.run("cd /run/billet/checkout && git init -q -b main && git config user.email octocat@example.com && " +
		"git config user.name octocat && echo one > a.txt && git add a.txt && git commit -qm first && " +
		"git remote add origin https://example.com/acme/test.git && " +
		"git config remote.origin.push refs/heads/main:refs/heads/main && " +
		"git config branch.main.remote origin && git config branch.main.merge refs/heads/main")
	src.run("echo two > a.txt && echo draft > notes.txt && mkdir -p deep/er && echo nested > deep/er/c.txt && " +
		"ln -s a.txt link")

	// A WRITER THAT NEVER PAUSES, one whole line a write, across the view: nothing is
	// synced first, so only the view's hold and write-back can put what came before it in
	// the fork, and a copy of a write torn by the snapshot would break the count.
	// The job is started with `& true`, since the shell's run appends `; echo`, which may
	// not follow a bare `&`.
	src.run("(i=0; while [ $i -lt 2400 ]; do echo $i >> busy.log; i=$((i+1)); sleep 0.05; done) " +
		">/dev/null 2>&1 & true")

	// HOW FAR IT HAD WRITTEN JUST BEFORE THE FORK WAS ASKED, written beside it and synced
	// by nothing: the fork must hold at least that much of the log, and the count itself,
	// and the writer must still have been writing when its view was taken.
	src.run("sleep 1 && test -s busy.log && wc -l < busy.log > count-at-fork")

	began := time.Now()

	fork, err := ctl.Fork(t.Context(), source.ID, "s0-fork", "s0/forked", "octocat")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	volumes = append(volumes, fork.Volume)

	waitUntilWithin(t, 5*time.Minute, "fork "+fork.ID+" to run", func() bool {
		got := workspaceIn(t, s, fork.ID)
		if got.CurrentCompute != "" && !slices.Contains(computes, got.CurrentCompute) {
			computes = append(computes, got.CurrentCompute)
		}

		if got.State == workspace.StateDestroyed {
			t.Fatalf("the fork was destroyed on a request by %q", got.RequestedBy)
		}

		fork = got

		return got.State == workspace.StateRunning
	})

	t.Logf("the fork ran, its checkout copied, %s after it was asked", time.Since(began).Round(time.Second))

	if got := workspaceIn(t, s, source.ID); got.State != workspace.StateRunning ||
		got.CurrentCompute != source.CurrentCompute {
		t.Fatalf("the fork took its source to %s on %s", got.State, got.CurrentCompute)
	}

	// THE FORK'S CHECKOUT IS ITS SOURCE'S, on its own branch with its index and worktree
	// kept, and nothing in it pushes, or tracks, the source's branch.
	dup := openGuestShell(t, s, fork.CurrentCompute)
	dup.run(`cd /run/billet/checkout && test "$(git rev-parse --abbrev-ref HEAD)" = s0/forked`)
	dup.run(`test "$(git log -1 --format=%s)" = first && test "$(git show HEAD:a.txt)" = one`)
	dup.run(`test "$(cat a.txt)" = two && test "$(cat notes.txt)" = draft && test "$(cat deep/er/c.txt)" = nested`)
	dup.run(`test "$(readlink link)" = a.txt && test "$(git status --porcelain=v1 -- a.txt)" = " M a.txt"`)
	dup.run(`test "$(git status --porcelain=v1 -- notes.txt)" = "?? notes.txt"`)
	dup.run(`! git config --get remote.origin.push && ! git config --get branch.main.remote && ` +
		`! git config --get branch.main.merge && ! git config --get branch.s0/forked.remote && ` +
		`git fsck --connectivity-only --no-progress`)
	dup.run(`test -s busy.log && awk 'NR-1 != $0 { exit 1 }' busy.log`)
	dup.run(`test -s count-at-fork && test "$(wc -l < busy.log)" -ge "$(cat count-at-fork)" && ` +
		`test "$(wc -l < busy.log)" -lt 2400`)
	dup.run(`test "$(stat -c %U .git)" = "$(stat -c %U .)" && ! test -e .billet-clone`)

	// NEITHER SEES WHAT THE OTHER WRITES AFTER.
	dup.run("echo fork > fork-only.txt && git add fork-only.txt && git commit -qm 'fork only' && sync")
	src.run("echo source > source-only.txt && sync")
	dup.run("! test -e source-only.txt")
	src.run("! test -e fork-only.txt && test \"$(git log -1 --format=%s)\" = first")

	// THE VIEW IS GONE ONCE THE FORK RUNS: no snapshot on the source's volume and no clone
	// of it for the fork.
	waitUntilWithin(t, 2*time.Minute, "the fork's view to be let go of", func() bool {
		var snaps []struct{ Name string }

		env.rbdJSON(t, &snaps, "snap", "ls", env.ceph.CachePool+"/"+source.Volume)

		for _, snap := range snaps {
			if strings.HasPrefix(snap.Name, "view-") {
				return false
			}
		}

		return !env.volumeListed(t, ceph.ForkViewPrefix+fork.CurrentCompute)
	})

	for _, ws := range []workspace.Workspace{fork, source} {
		if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
			t.Fatalf("request destroy: %v", err)
		}
	}

	for _, ws := range []workspace.Workspace{fork, source} {
		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateDestroyed
		})
	}
}
