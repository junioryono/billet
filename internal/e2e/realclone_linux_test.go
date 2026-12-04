package e2e

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A NEW WORKSPACE'S CHECKOUT IS ITS REPOSITORY, CLONED IN ITS GUEST, AND A REFUSED CLONE
// SAYS WHY (#1150), on a real Firecracker host through the control plane: a create at a
// branch is cloned at that branch's head, which the guest says and GitHub's own answer
// confirms, and a create at a ref the repository has not is refused for it while its
// workspace runs on.
//
// It clones BILLET_TEST_CLONE_REPOSITORY (owner/name, a public repository, so GitHub never
// asks git for the stand-in token the stack mints and the clone rides beside) at
// BILLET_TEST_CLONE_REF, a branch of it, and skips without them or wherever
// requireRealWorkspaceHost does. Its golden generation's agent and billet must be this
// branch's (the clone and its status service); every image, volume, jail and snapshot it
// makes is named for it and removed.
func TestRealFirecrackerWorkspaceClonesItsRepository(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	repository, ref := os.Getenv("BILLET_TEST_CLONE_REPOSITORY"), os.Getenv("BILLET_TEST_CLONE_REF")
	if repository == "" || ref == "" {
		t.Skip("BILLET_TEST_CLONE_REPOSITORY and BILLET_TEST_CLONE_REF name a public repository and a branch of it")
	}

	owner, _, _ := strings.Cut(repository, "/")

	// WHAT GITHUB SAYS THE BRANCH'S HEAD IS, asked from this host, as the guest's clone is.
	head := lsRemote(t, repository, ref)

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

			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		for _, volume := range volumes {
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
		Scope: repository, Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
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

	create := func(name, ref string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: owner, Repository: repository, Name: name, GoldenID: golden.ID,
			By: "octocat", Ref: ref,
		})
		if err != nil {
			t.Fatalf("Create %s at %s: %v", name, ref, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)

		return ws
	}

	began := time.Now()
	cloned := create("s0-cloned", ref)
	missing := create("s0-missing", "s0-no-such-branch")

	for _, ws := range []workspace.Workspace{cloned, missing} {
		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.ID+"'s clone to be settled", func() bool {
			return workspaceIn(t, s, ws.ID).Clone != workspace.ClonePending
		})
	}

	t.Logf("both clones settled %s after the creates", time.Since(began).Round(time.Second))

	got := workspaceIn(t, s, cloned.ID)
	if got.Clone != workspace.CloneCloned || got.CloneRefusal != "" {
		t.Fatalf("the clone of %s@%s is %q/%q, want cloned", repository, ref, got.Clone, got.CloneRefusal)
	}

	// THE COMMIT THE GUEST SAYS ITS CHECKOUT HOLDS IS THE ONE GITHUB NAMES THE BRANCH'S HEAD.
	reporter, ok := s.provider.(provider.CloneReporter)
	if !ok {
		t.Fatal("the stack's provider says nothing of a clone")
	}

	said, err := reporter.CloneOutcome(t.Context(), provider.InstanceName(got.CurrentCompute), got.ID)

	// A BRANCH THAT MOVED WHILE THE GOLDEN WAS BUILT IS ASKED AGAIN, so only a checkout at
	// neither head fails.
	if err == nil && said.Commit != head {
		head = lsRemote(t, repository, ref)
	}

	if err != nil || said.Commit != head {
		t.Fatalf("the guest says its checkout holds %q (%v), and GitHub names %s@%s %s", said.Commit, err,
			repository, ref, head)
	}

	refused := workspaceIn(t, s, missing.ID)
	if refused.Clone != workspace.CloneRefused || refused.CloneRefusal != workspace.CloneRefNotFound ||
		refused.State != workspace.StateRunning {
		t.Fatalf("the create at a ref the repository has not is %s with its clone %q/%q, want running, refused "+
			"ref_not_found", refused.State, refused.Clone, refused.CloneRefusal)
	}

	t.Logf("cloned %s@%s at %s in its guest; the missing ref says: %s", repository, ref, head,
		refused.CloneRefusal.Describe(repository, "s0-no-such-branch", golden.ID))

	for _, ws := range []workspace.Workspace{cloned, missing} {
		if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
			t.Fatalf("request destroy: %v", err)
		}
	}

	for _, ws := range []workspace.Workspace{cloned, missing} {
		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateDestroyed
		})
	}
}

// lsRemote is the commit GitHub names repository's branch's head, asked anonymously.
func lsRemote(t *testing.T, repository, branch string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "ls-remote", "--exit-code",
		"https://github.com/"+repository+".git", "refs/heads/"+branch)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ask GitHub for %s@%s: %v", repository, branch, err)
	}

	commit, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if len(commit) != 40 {
		t.Fatalf("GitHub named %s@%s %q, which is not a commit", repository, branch, commit)
	}

	return commit
}
