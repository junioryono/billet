//go:build linux

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A CONVERSATION BEGUN IN ONE WORKSPACE IS RESUMED IN ANOTHER, ON A REAL FIRECRACKER HOST
// AND A REAL CEPHFS HOME (#1037's done-when): workspace A's agent is started on a
// conversation of billet's; the owner signs the home in and takes a turn there, through
// BILLET_TEST_LOGIN_HOLD; A is removed; workspace B, created to resume that conversation,
// starts its agent on it with --resume from the same home, and the owner sees it
// continue. Between the two it records where the transcript is in the home, which is the
// key the agent keeps a conversation by, and what the agent does with an id it already
// holds, an id it does not, and two agents on one conversation. At its end the agent is
// signed out, so the login made for the run is revoked.
//
// It skips without BILLET_TEST_LOGIN_HOLD as well as wherever the homes test does: a
// conversation needs a person's sign-in, which no test can make for them.
func TestRealFirecrackerAConversationIsResumedInANewWorkspace(t *testing.T) {
	env := requireRealWorkspaceHost(t)
	homes := requireRealHomes(t)

	hold, err := time.ParseDuration(os.Getenv("BILLET_TEST_LOGIN_HOLD"))
	if err != nil || hold <= 0 {
		t.Skip("set BILLET_TEST_LOGIN_HOLD: a conversation needs its owner's sign-in")
	}

	var (
		current     provider.Provider
		computes    []string
		volumes     []string
		golden      workspace.Golden
		given       = map[string]agentauth.Owner{}
		provisioner *ceph.Homes
		signedOut   bool
		lastShell   *homeShell
	)

	octocat := agentauth.Owner{Org: 9919, User: homeOwnerIDs["octocat"]}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		// THE LOGIN MADE FOR THE RUN IS REVOKED BEFORE ANYTHING IS TORN DOWN, from the newest
		// guest still running, whatever failed above.
		if !signedOut && lastShell != nil {
			out, status := lastShell.run(t, "sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude "+
				"timeout 60 /usr/local/bin/claude auth logout </dev/null")
			t.Logf("cleanup: the agent's sign-out answered %s: %s", status, out)
		}

		settled := map[string]bool{}

		for _, c := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(c)); err != nil {
					t.Logf("cleanup: destroy %s: %v", c, err)
				}

				_, found, err := current.Find(ctx, provider.InstanceName(c))
				if owner, ok := given[c]; ok && provisioner != nil && err == nil && !found {
					if err := provisioner.Revoke(ctx, owner, c); err != nil {
						t.Logf("cleanup: revoke %s's key: %v", c, err)
					} else {
						settled[c] = true
					}
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		for _, v := range volumes {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+v)
			env.purgeTrashed(t, ctx, v)
		}

		// THE OWNER'S HOME, AND THE CONVERSATION AND LOGIN IN IT, once every VMM of theirs
		// is gone and its key revoked.
		if provisioner != nil {
			all := len(computes) > 0
			for _, c := range computes {
				all = all && settled[c]
			}

			if all {
				out, err := exec.CommandContext(ctx, "ceph", "--conf", homes.cfg.ConfPath, "--keyring",
					homes.adminKeyring, "fs", "subvolume", "rm", homes.cfg.Homes.FS, provisioner.Name(octocat),
					"--group_name", homes.cfg.Homes.Group, "--force").CombinedOutput()
				if err != nil {
					t.Errorf("cleanup: remove the home: %v: %s", err, bytes.TrimSpace(out))
				}
			} else {
				t.Errorf("cleanup: the home %s is left: a VMM of its owner is not proved gone", provisioner.Name(octocat))
			}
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

	nodeHomes := func(t *testing.T, deployment string) map[string]node.HomeAttacher {
		t.Helper()

		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &homes.cfg}}, deployment)
		if err != nil {
			t.Fatalf("app.NodeHomes: %v", err)
		}

		if provisioner, err = ceph.NewHomes(homes.cfg, deployment); err != nil {
			t.Fatalf("ceph.NewHomes: %v", err)
		}

		return attachers
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(ownersWriteAccess{}),
		withNodeHomes(nodeHomes), withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com",
					"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com"}}},
				Homes: &config.HomesConfig{Backend: config.HomesCephFS},
			}
		}))
	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	})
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

	waitUntilWithin(t, time.Minute, "the node's fingerprint", func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	started := func(req workspacectl.CreateRequest) (workspace.Workspace, *homeShell) {
		t.Helper()

		req.Owner, req.Organisation, req.GoldenID, req.By = "octocat", "acme", golden.ID, "octocat"
		req.OwnerID = homeOwnerIDs["octocat"]

		ws, err := ctl.Create(t.Context(), req)
		if err != nil {
			t.Fatalf("Create %s: %v", req.Name, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)
		given[ws.CurrentCompute] = octocat

		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.Name+" to run", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
		})

		sh := openHomeShell(t, s.provider, provider.InstanceName(workspaceIn(t, s, ws.ID).CurrentCompute))
		lastShell = sh

		// THE AGENT'S UNIT REPORTS ACTIVE ONCE ITS SESSION HAS STAYED UP, about 10 s.
		waitUntilWithin(t, 2*time.Minute, "workspace "+ws.Name+"'s agent to run", func() bool {
			out, _ := sh.run(t, "systemctl is-active billet-guest-coding-agent.service")

			return out == "active"
		})

		return ws, sh
	}

	// agentArgv is the running agent's command line, as its guest's process table has it.
	agentArgv := func(sh *homeShell) string {
		out, status := sh.run(t, "pgrep -a -u runner -x claude || pgrep -a -u runner -f '/usr/local/bin/claude'")
		if status != "0" {
			t.Fatalf("no agent runs in the guest (%s): %s", status, out)
		}

		return out
	}

	// A: BEGUN ON A CONVERSATION OF BILLET'S, signed in and spoken to by the owner.
	a, shA := started(workspacectl.CreateRequest{Repository: "acme/test", Name: "resume-a"})
	conversation := a.Conversation

	if workspace.CheckConversation(conversation) != nil || a.ConversationResumed {
		t.Fatalf("workspace A is on conversation %q (resumed %t), want one of billet's, begun", conversation,
			a.ConversationResumed)
	}

	if argv := agentArgv(shA); !strings.Contains(argv, "--session-id "+conversation) ||
		strings.Contains(argv, "--continue") || strings.Contains(argv, "--resume") {
		t.Fatalf("A's agent runs %q, want it begun under --session-id %s", argv, conversation)
	}

	t.Logf("A's agent: %s", agentArgv(shA))
	t.Logf("SIGN IN with /login, take one turn, and say something to recall; then detach (ctrl-b d). "+
		"Conversation %s, at most %s", conversation, hold)
	holdForLogin(t, s.provider, provider.InstanceName(workspaceIn(t, s, a.ID).CurrentCompute))

	// THE TRANSCRIPT, WHERE THE AGENT KEEPS IT: under the home's claude/projects/, in a
	// directory named for the working directory. Measured here, not assumed.
	where, status := shA.run(t, "find /var/lib/billet/home/claude/projects -name '"+conversation+".jsonl' "+
		"-printf '%h %s\\n'")
	if status != "0" || where == "" {
		t.Fatalf("no transcript of conversation %s in the home (%s): %q; was a turn taken?", conversation, status,
			where)
	}

	t.Logf("MEASURED: A's transcript is at %s (directory, bytes)", where)

	// A REMOVED, with discard: its checkout holds nothing of the conversation, which is in
	// the home.
	if err := s.alloc.RequestRemoval(t.Context(), a.ID, "octocat", false); err != nil {
		t.Fatalf("remove A: %v", err)
	}

	waitUntilWithin(t, 3*time.Minute, "workspace A to be destroyed", func() bool {
		return workspaceIn(t, s, a.ID).State == workspace.StateDestroyed
	})

	// B: CREATED TO RESUME IT, from the same home.
	b, shB := started(workspacectl.CreateRequest{Name: "resume-b", Resume: conversation, Ref: "main"})

	if b.Repository != "acme/test" || b.Conversation != conversation || !b.ConversationResumed {
		t.Fatalf("B is %s on %q (resumed %t), want acme/test resuming %s", b.Repository, b.Conversation,
			b.ConversationResumed, conversation)
	}

	argv := agentArgv(shB)
	if !strings.Contains(argv, "--resume "+conversation) || strings.Contains(argv, "--continue") ||
		strings.Contains(argv, "--session-id") {
		t.Fatalf("B's agent runs %q, want it resuming %s", argv, conversation)
	}

	t.Logf("B's agent: %s", argv)

	if again, _ := shB.run(t, "find /var/lib/billet/home/claude/projects -name '"+conversation+".jsonl' "+
		"-printf '%h %s\\n'"); again == "" {
		t.Fatalf("B's guest finds no transcript of %s in the shared home", conversation)
	} else {
		t.Logf("MEASURED: B's guest finds the transcript at %s", again)
	}

	// WHAT THE AGENT DOES WITH AN ID IT HOLDS, AN ID IT DOES NOT, AND A SECOND AGENT ON ONE
	// CONVERSATION, each its own print run in B, bounded, recorded as measured.
	for _, probe := range []struct{ name, args string }{
		{"--session-id of an id the home already holds", "--session-id " + conversation},
		{"--resume of an id the home does not hold", "--resume 00000000-0000-4000-8000-000000000000"},
		{"a second agent resuming the conversation B's agent is on", "--resume " + conversation},
	} {
		out, status := shB.run(t, "cd "+mustCheckoutDir(t, "acme/test")+" && sudo -u runner env "+
			"CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude timeout 120 /usr/local/bin/claude -p "+probe.args+
			" 'Reply with the single word ok.' </dev/null 2>&1 | tail -c 400")
		t.Logf("MEASURED: %s: status %s: %s", probe.name, status, out)
	}

	t.Logf("CONFIRM that B's agent continues the conversation from A, then detach (ctrl-b d)")
	holdForLogin(t, s.provider, provider.InstanceName(workspaceIn(t, s, b.ID).CurrentCompute))

	// SIGNED OUT, so the login the run made is revoked with its token.
	out, status := shB.run(t, "sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude "+
		"timeout 60 /usr/local/bin/claude auth logout </dev/null")
	t.Logf("the agent's sign-out answered %s: %s", status, out)

	signedOut = status == "0"
	if !signedOut {
		t.Errorf("the agent could not be signed out (%s): %s; revoke the session at claude.ai", status, out)
	}
}

// mustCheckoutDir is the checkout's path for repository, as billet names it.
func mustCheckoutDir(t *testing.T, repository string) string {
	t.Helper()

	dir, err := workspace.CheckoutDir(repository)
	if err != nil {
		t.Fatal(err)
	}

	return dir
}
