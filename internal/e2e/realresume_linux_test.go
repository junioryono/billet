//go:build linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"regexp"
	"strconv"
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
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}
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
		// keeper is the compute of the workspace kept on the home for the sign-out.
		keeper string
		// signedIn says the owner's sign-in was asked for, before which no login can be live.
		signedIn bool
	)

	octocat := agentauth.Owner{Org: 9919, User: homeOwnerIDs["octocat"]}

	// signOut revokes the agent's sign-in, bounded and reading nothing.
	const signOut = "sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude " +
		"timeout 60 /usr/local/bin/claude auth logout </dev/null"

	// marker is what the owner tells A's agent, which B's resumed conversation recalls; nonce
	// is what B is asked with, which must land in A's transcript.
	marker, nonce := "billet-"+rand.Text()[:10], "q-"+rand.Text()[:10]

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		// A LOGIN NOT REVOKED IS SAID, whatever else failed: the sign-out ran in a cleanup of
		// its own, before the stack's sweep destroyed the guests.
		if signedIn && !signedOut {
			t.Errorf("cleanup: the run's sign-in may still be live; revoke its session at claude.ai")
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

		// A CHECKOUT ONLY ONCE ITS COMPUTE IS PROVED GONE, never one a VMM may still use.
		for i, v := range volumes {
			if !settled[computes[i]] {
				t.Errorf("cleanup: the checkout %s is left: its compute %s is not proved gone", v, computes[i])

				continue
			}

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
					homes.adminKeyring, "fs", "subvolume", "rm", homes.cfg.FS, provisioner.Name(octocat),
					"--group_name", homes.cfg.Group, "--force").CombinedOutput()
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

		// THE NODE CARRIES ITS GUESTS TO THE CLUSTER AND HOLDS NO IDENTITY (#1157); the test's
		// own provisioner, the control plane's identity, only reads keys back and cleans up.
		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{
			User: "billet", Homes: &config.CephHomesConfig{PublicNetwork: homes.network}}}})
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
				Homes: &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &homes.cfg},
			}
		}))
	stop := s.run(t)
	defer stop()

	// A FAILED RUN KEEPS ITS GUESTS' LOGS: registered before the sign-out, so it runs after
	// it, never delaying the login's revocation, and before the stack's sweep destroys the
	// guests, from every guest still running, each through a terminal of its own. Signed
	// out, a guest still holds everything this keeps.
	t.Cleanup(func() {
		if !t.Failed() || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for i := len(computes) - 1; i >= 0; i-- {
			instance := provider.InstanceName(computes[i])

			in, found, err := current.Find(ctx, instance)
			if err != nil {
				t.Logf("diagnosis: whether %s is running could not be read, so nothing of it is kept", instance)

				continue
			}

			if !found || in == nil || !in.Running {
				t.Logf("diagnosis: %s is not running, so nothing of it is kept", instance)

				continue
			}

			sh, closeShell, err := openHomeShellErr(ctx, current, instance, time.Minute)
			if err != nil {
				t.Logf("diagnosis: no terminal could be opened in %s, so nothing of it is kept", instance)

				continue
			}

			out, status, err := sh.runErr(guestDiagnosis)
			closeShell()

			// A READ THAT DID NOT END is said as such: its error quotes the terminal it read.
			if err != nil {
				t.Logf("diagnosis of %s: its terminal's answer did not end (status %q)", instance, status)

				continue
			}

			t.Logf("diagnosis of %s, kept before its teardown:\n%s", instance, diagnosisLines(out))
		}
	})

	// THE LOGIN MADE FOR THE RUN IS REVOKED BEFORE ANYTHING IS TORN DOWN, whatever failed:
	// registered after the stack, so it runs before the stack's sweep destroys the guests,
	// from a guest still running, through a terminal whose lifetime is its own, and alone,
	// so a failure here stops no teardown.
	t.Cleanup(func() {
		if !signedIn || signedOut || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		signedOut = signOutFrom(t, ctx, current, []string{keeper}, computes)
	})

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

		// THE AGENT'S UNIT REPORTS ACTIVE ONCE ITS SESSION HAS STAYED UP, about 10 s.
		waitUntilWithin(t, 2*time.Minute, "workspace "+ws.Name+"'s agent to run", func() bool {
			out, _ := sh.run(t, "systemctl is-active billet-guest-coding-agent.service")

			return out == "active"
		})

		return ws, sh
	}

	// agentMode is how the agent in its pane runs conversation, judged in the guest from that
	// one process's command line, which never leaves it: begun (--session-id of it), resumed
	// (--resume of it), or other, neither or with --continue or the other flag beside.
	agentMode := func(sh *homeShell, conversation string) string {
		out, status := sh.run(t, agentTmux+"list-panes -t "+agentPane+" -F '#{pane_pid}' | head -n 1 | "+
			"{ read -r pid && a=\" $(tr '\\0' ' ' </proc/$pid/cmdline) \" && case $a in "+
			"*' --continue '*) echo other ;; "+
			"*' --session-id "+conversation+" '*) case $a in *' --resume '*) echo other ;; *) echo begun ;; esac ;; "+
			"*' --resume "+conversation+" '*) case $a in *' --session-id '*) echo other ;; *) echo resumed ;; esac ;; "+
			"*) echo other ;; esac; }")
		if status != "0" {
			t.Fatalf("no agent runs in the guest's pane (%s): %s", status, out)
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

	if mode := agentMode(shA, conversation); mode != "begun" {
		t.Fatalf("A's agent runs conversation %s as %q, want it begun under --session-id", conversation, mode)
	}

	t.Logf("A's agent: begun under --session-id %s", conversation)

	// A KEEPER ON THE SAME HOME, on a conversation of its own, from which the run's login can
	// be revoked whatever fails between A's removal and B's start.
	kept, shK := started(workspacectl.CreateRequest{Repository: "acme/test", Name: "resume-keeper"})
	keeper = kept.CurrentCompute

	// THE ASK THIS RUN ENDS WITH WORKS BEFORE THE OWNER SPENDS ANY TIME: the same send and
	// capture reach A's pane now, an empty send typing nothing on the owner's screen.
	if out, status := shA.run(t, agentTmux+"send-keys -t "+agentPane+" -l '' && "+agentTmux+"capture-pane -p -t "+
		agentPane+" -S -1 >/dev/null"); status != "0" {
		t.Fatalf("the agent's pane cannot be reached the way B's is asked later (%s): %s", status, out)
	}

	signedIn = true
	t.Logf("SIGN IN with /login, then tell the agent: \"My codename for this session is %s.\" and wait for its "+
		"answer; then detach (ctrl-b d). Conversation %s, at most %s", marker, conversation, hold)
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

	// A'S TURN IS IN IT, and what it held as A left it is what B must append to: its bytes
	// counted and hashed in the guest, the path never carried through shell text. BYTES, NOT
	// LINES: a turn cut off as it was written (an agent ended by a ctrl-c) may end without a
	// newline, and a line count would never search it.
	held, status := shA.run(t, "set -o pipefail; f=$(find /var/lib/billet/home/claude/projects -name '"+
		conversation+".jsonl') && [ \"$(printf '%s\\n' \"$f\" | wc -l)\" = 1 ] && n=$(stat -c %s \"$f\") && "+
		"head -c \"$n\" \"$f\" | grep -F -- '"+marker+"' >/dev/null && "+
		"d=$(head -c \"$n\" \"$f\" | sha256sum | cut -c1-64) && printf '%s %s\\n' \"$n\" \"$d\"")
	heldBytes, heldSum, cut := strings.Cut(strings.TrimSpace(held), " ")
	heldN, err := strconv.Atoi(heldBytes)
	if status != "0" || !cut || err != nil || heldN < 1 || len(heldSum) != 64 {
		// WHAT THE TRANSCRIPT HOLDS, COUNTED, never quoted: its lines and bytes, and how often
		// A's word is anywhere in it.
		counts, _ := shA.run(t, "f=$(find /var/lib/billet/home/claude/projects -name '"+conversation+
			".jsonl'); wc -lc <\"$f\"; grep -c -F -- '"+marker+"' \"$f\"")
		t.Fatalf("A's one transcript does not hold A's word %s (%s): %q; lines, bytes and matches: %q", marker,
			status, held, counts)
	}

	// A REMOVED, with discard: its checkout holds nothing of the conversation, which is in
	// the home.
	if err := s.alloc.RequestRemoval(t.Context(), a.ID, "octocat", false); err != nil {
		t.Fatalf("remove A: %v", err)
	}

	waitUntilWithin(t, 3*time.Minute, "workspace A to be destroyed", func() bool {
		return workspaceIn(t, s, a.ID).State == workspace.StateDestroyed
	})

	// THE TRANSCRIPT AS ANOTHER GUEST OF THE OWNER READS IT (#1316): its size, and the hash of
	// as many of its first bytes as A held, read in sh's guest. Equal to what A held, the
	// home kept A's conversation; less, something lost or rewrote it.
	transcriptIn := func(sh *homeShell) (string, string) {
		return sh.run(t, "set -o pipefail; f=$(find /var/lib/billet/home/claude/projects -name '"+conversation+
			".jsonl') && [ \"$(printf '%s\\n' \"$f\" | wc -l)\" = 1 ] && n=$(stat -c %s \"$f\") && "+
			"d=$(head -c "+heldBytes+" \"$f\" | sha256sum | cut -c1-64) && printf '%s %s\\n' \"$n\" \"$d\"")
	}

	// whole says whether what transcriptIn read holds A's bytes, as A held them, at its start.
	whole := func(read, status string) bool {
		size, sum, cut := strings.Cut(strings.TrimSpace(read), " ")
		n, err := strconv.Atoi(size)

		return status == "0" && cut && err == nil && n >= heldN && sum == heldSum
	}

	// ONCE A IS GONE AND BEFORE B EXISTS, from the keeper: what A's stop left in the home.
	afterA, status := transcriptIn(shK)
	t.Logf("MEASURED: the keeper reads the transcript after A's destroy, before B: %s (A held %s)", afterA,
		heldBytes)

	if !whole(afterA, status) {
		t.Fatalf("A's destroy left the home without A's conversation as A held it: the keeper reads %q (%s), A "+
			"held %s bytes", afterA, status, heldBytes)
	}

	// B: CREATED TO RESUME IT, from the same home.
	b, shB := started(workspacectl.CreateRequest{Name: "resume-b", Resume: conversation, Ref: "main"})

	// ONCE B'S AGENT HAS STARTED, from the keeper and from B, at once and twenty seconds on:
	// what B's agent's resume did to the transcript.
	for _, at := range []time.Duration{0, 20 * time.Second} {
		time.Sleep(at)

		fromKeeper, statusK := transcriptIn(shK)
		fromB, statusB := transcriptIn(shB)
		t.Logf("MEASURED: %s after B's agent started, the keeper reads %s and B reads %s", at, fromKeeper, fromB)

		if !whole(fromKeeper, statusK) || !whole(fromB, statusB) {
			t.Fatalf("B's agent's resume left the transcript without A's conversation as A held it: the keeper "+
				"reads %q (%s) and B %q (%s), A held %s bytes", fromKeeper, statusK, fromB, statusB, heldBytes)
		}
	}

	if b.Repository != "acme/test" || b.Conversation != conversation || !b.ConversationResumed {
		t.Fatalf("B is %s on %q (resumed %t), want acme/test resuming %s", b.Repository, b.Conversation,
			b.ConversationResumed, conversation)
	}

	if mode := agentMode(shB, conversation); mode != "resumed" {
		t.Fatalf("B's agent runs conversation %s as %q, want it resumed under --resume", conversation, mode)
	}

	t.Logf("B's agent: resuming %s under --resume", conversation)

	again, status := shB.run(t, "find /var/lib/billet/home/claude/projects -name '"+conversation+".jsonl' "+
		"-printf '%h %s\\n'")
	if status != "0" || again == "" {
		t.Fatalf("B's guest finds no transcript of %s in the shared home (%s): %q", conversation, status, again)
	}

	t.Logf("MEASURED: B's guest finds the transcript at %s", again)

	// claudeIn runs the agent once in B's checkout, as the runner, bounded, keeping its own
	// exit status through the truncation of what it printed.
	claudeIn := func(args, prompt string) (string, string) {
		return shB.run(t, "set -o pipefail; cd "+mustCheckoutDir(t, "acme/test")+" && sudo -u runner env "+
			"CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude timeout 120 /usr/local/bin/claude -p "+args+" '"+prompt+
			"' </dev/null 2>&1 | tail -c 400")
	}

	// THE CONVERSATION CONTINUES IN B'S OWN AGENT, the one its unit started in its
	// checkout from the home: asked in its tmux session, it recalls what only A was told.
	if out, status := shB.run(t, agentTmux+"send-keys -t "+agentPane+" -l 'Question "+nonce+": reply with only my "+
		"codename for this session.' && "+agentTmux+"send-keys -t "+agentPane+" Enter"); status != "0" {
		// WHAT B'S GUEST SAW is kept by the failed run's cleanup, before anything is torn
		// down.
		t.Fatalf("could not ask B's agent (%s): %s", status, out)
	}

	// ITS ANSWER IS WHAT FOLLOWS THE QUESTION in the pane, never the word A was told: judged
	// in the guest, after the question's last appearance, so the pane's text never leaves it
	// (a screen may show a sign-in's URL or code) and only the verdict comes back.
	waitUntilWithin(t, 3*time.Minute, "B's agent to recall A's word", func() bool {
		verdict, status := shB.run(t, agentTmux+"capture-pane -p -t "+agentPane+" -S -200 | awk -v q='Question "+
			nonce+"' -v m='"+marker+"' '{ s = $0; while ((i = index(s, q)) > 0) { asked = 1; told = 0; "+
			"s = substr(s, i + length(q)) } } asked && index(s, m) { told = 1 } "+
			"END { print (told ? \"recalled\" : (asked ? \"asked\" : \"unasked\")) }'")

		return status == "0" && verdict == "recalled"
	})

	// AND ITS TURN IS IN A'S TRANSCRIPT: the conversation it continued is A's, not a memory
	// of it.
	// THE PATH IS FOUND IN THE GUEST, never carried through shell text: one transcript of
	// the conversation, and B's question in it.
	// APPENDED, NOT REPLACED: its first bytes are A's as A left them, and B's question
	// comes after them.
	if out, status := shB.run(t, "set -o pipefail; f=$(find /var/lib/billet/home/claude/projects -name '"+
		conversation+".jsonl') && [ \"$(printf '%s\\n' \"$f\" | wc -l)\" = 1 ] && head -c "+heldBytes+
		" \"$f\" | sha256sum | cut -c1-64 && tail -c +$(("+heldBytes+" + 1)) \"$f\" | grep -c -F -- '"+nonce+
		"'"); status != "0" || !strings.HasPrefix(out, heldSum+"\n") || strings.HasSuffix(out, "\n0") {
		t.Fatalf("B's question %s is not appended to A's one transcript as A left it (%s): %s", nonce, status, out)
	}

	t.Logf("MEASURED: B's own agent recalled A's word %s, its turn appended to A's transcript", marker)

	// WHAT THE AGENT DOES WITH AN ID IT HOLDS, AN ID IT DOES NOT, AND A SECOND AGENT ON ONE
	// CONVERSATION, each its own print run in B, bounded, recorded as measured.
	for _, probe := range []struct{ name, args string }{
		{"--session-id of an id the home already holds", "--session-id " + conversation},
		{"--resume of an id the home does not hold", "--resume 00000000-0000-4000-8000-000000000000"},
		{"a second agent resuming the conversation B's agent is on", "--resume " + conversation},
	} {
		out, status := claudeIn(probe.args, "Reply with the single word ok.")
		t.Logf("MEASURED: %s: status %s: %s", probe.name, status, out)
	}

	t.Logf("CONFIRM that B's agent continues the conversation from A, then detach (ctrl-b d)")
	// A SHORTER HOLD TO CONFIRM, so the guard's window stays bounded.
	holdTerminal(t, s.provider, provider.InstanceName(workspaceIn(t, s, b.ID).CurrentCompute),
		min(hold, 5*time.Minute))

	// SIGNED OUT, so the login the run made is revoked with its token.
	out, status := shB.run(t, signOut)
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

// signOutFrom signs the run's agent out from a guest still running on the home, trying
// first the guests it names and then every other, newest first, each through a terminal of
// its own that lasts as long as ctx: one whose terminal or sign-out fails passes to the
// next. It says whether one did.
func signOutFrom(t *testing.T, ctx context.Context, p provider.Provider, first, computes []string) bool {
	t.Helper()

	order := append([]string{}, first...)
	for i := len(computes) - 1; i >= 0; i-- {
		order = append(order, computes[i])
	}

	tried := map[string]bool{}

	for _, c := range order {
		if c == "" || tried[c] {
			continue
		}

		tried[c] = true
		instance := provider.InstanceName(c)

		if in, found, err := p.Find(ctx, instance); err != nil || !found || in == nil || !in.Running {
			continue
		}

		sh, closeShell, err := openHomeShellErr(ctx, p, instance, time.Minute)
		if err != nil {
			t.Logf("cleanup: no terminal in %s: %v", instance, err)

			continue
		}

		out, status, err := sh.runErr("sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude " +
			"timeout 60 /usr/local/bin/claude auth logout </dev/null")
		closeShell()

		t.Logf("cleanup: the agent's sign-out from %s answered %s (%v): %s", instance, status, err, out)

		if err == nil && status == "0" {
			return true
		}
	}

	return false
}

// guestDiagnosis is what a failed run keeps of a guest with an agent (#1037), as counts,
// numbers and fixed words alone, never text the guest wrote: the agent's version number,
// whether its tmux session is there, its pane's pid and whether it is dead with what status,
// how many runner processes and agents run, its unit's state fields, the settle marker's
// deadline and word, and how many debug logs it keeps. Each command's own output beyond that,
// its errors included, is reduced to its exit status in the guest, since a name, a message or
// a listing there may show a sign-in's URL or code or a credential. Each line is bounded in
// time on its own, so one that stalls (a listing on the home's filesystem) loses nothing
// before it.
const guestDiagnosis = "" +
	"diag() { label=$1; shift; out=$(timeout 20 \"$@\" </dev/null 2>/dev/null); st=$?; " +
	"printf '== %s: %s (status %s)\\n' \"$label\" \"$(printf '%s' \"$out\" | tr -cd '0-9a-z=. \\n' | " +
	"tr '\\n' ' ' | head -c 300)\" \"$st\"; }; " +
	"diag 'claude version' sh -c '/usr/local/bin/claude --version | grep -oE \"^[0-9][0-9.]*\"'; " +
	"diag 'agent session there' sudo -u runner tmux -S /run/billet/agent/tmux.sock has-session -t =billet-agent; " +
	"diag 'agent pane pid dead status' sudo -u runner tmux -S /run/billet/agent/tmux.sock list-panes -t " +
	agentPane + " -F 'pid=#{pane_pid} dead=#{pane_dead} status=#{pane_dead_status}'; " +
	"diag 'runner processes' pgrep -c -u runner; " +
	"diag 'agents running' pgrep -c -u runner -x claude; " +
	"diag 'agent unit' sh -c 'systemctl show billet-guest-coding-agent.service -p ActiveState -p SubState " +
	"-p Result -p ExecMainStatus | tr \"[:upper:]\" \"[:lower:]\"'; " +
	"diag 'settle marker' sh -c 'sudo cat /run/billet/agent-settled | grep -oE \"^[0-9]+( (idle|owed))?$\"'; " +
	"diag 'debug logs kept' sh -c 'sudo ls /var/lib/billet/home/claude/debug | wc -l'"

const (
	// agentTmux is the agent's own tmux server, as its account.
	agentTmux = "sudo -u runner tmux -S /run/billet/agent/tmux.sock "
	// agentPane is the agent's pane, named by its session: send-keys and capture-pane take a
	// pane, and read "=billet-agent" without the colon as a window of that name, which the
	// agent's session does not have ("can't find pane", measured 2026-12-03 on tmux 3.4 in a
	// guest and 3.6 on its host), while has-session, list-panes and attach take it either way.
	agentPane = "'=billet-agent:'"
)

// diagnosisLine is one line guestDiagnosis prints: its label, its value and the command's
// status.
var diagnosisLine = regexp.MustCompile(`^== ([a-z ]+): (.*) \(status (\d+)\)$`)

// diagnosisValues is each label guestDiagnosis prints and the one grammar its value may have
// (counts, numbers and fixed words, empty when its command failed): a line under another label,
// or with another value, is not logged.
var diagnosisValues = map[string]*regexp.Regexp{
	"claude version":             regexp.MustCompile(`^(\d+(\.\d+)*)?$`),
	"agent session there":        regexp.MustCompile(`^$`),
	"agent pane pid dead status": regexp.MustCompile(`^(pid=\d+ dead=[01] status=\d*( |$))*$`),
	"runner processes":           regexp.MustCompile(`^\d*$`),
	"agents running":             regexp.MustCompile(`^\d*$`),
	"agent unit":                 regexp.MustCompile(`^((` + unitFields + `)( |$))*$`),
	"settle marker":              regexp.MustCompile(`^(\d+( (idle|owed))?)?$`),
	"debug logs kept":            regexp.MustCompile(`^\d*$`),
}

// unitFields is each field of the agent's unit guestDiagnosis keeps and the values systemd
// gives it, lower-cased and with their hyphens removed as the diagnosis prints them: an exit
// status in digits, and each state from systemd's own fixed set for a service.
const unitFields = `execmainstatus=\d+` +
	`|result=(success|exitcode|signal|coredump|timeout|resources|startlimithit|oomkill|protocol|watchdog|` +
	`corelimithit|unset)` +
	`|activestate=(active|inactive|failed|activating|deactivating|reloading|maintenance|refreshing)` +
	`|substate=(dead|condition|startpre|start|startpost|running|exited|reload|stop|stopwatchdog|stopsigterm|` +
	`stopsigkill|stoppost|finalwatchdog|finalsigterm|finalsigkill|failed|deadbeforeautorestart|` +
	`failedbeforeautorestart|deadresourcespinned|autorestart|autorestartqueued|cleaning)`

// diagnosisLines is what of out is guestDiagnosis's own lines, each label held to its own
// value's grammar here as well, and how many others there were, never their text: the
// terminal around them, and anything a guest could print in their shape, is the guest's.
func diagnosisLines(out string) string {
	var kept []string

	others := 0

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}

		m := diagnosisLine.FindStringSubmatch(line)
		if m == nil {
			others++

			continue
		}

		value := strings.TrimSpace(m[2])
		if grammar, ok := diagnosisValues[m[1]]; !ok || !grammar.MatchString(value) {
			others++

			continue
		}

		kept = append(kept, "== "+m[1]+": "+value+" (status "+m[3]+")")
	}

	return strings.Join(kept, "\n") + "\n(" + strconv.Itoa(others) + " other lines of the terminal not shown)"
}

// THE DIAGNOSIS LOGS ONLY ITS OWN LINES, each value in its label's grammar: a guest's prompt,
// a sign-in URL, or free text in a line of the diagnosis's shape under a real label, is
// counted and never shown.
func TestTheDiagnosisLogsOnlyValuesInTheirGrammar(t *testing.T) {
	t.Parallel()

	out := strings.Join([]string{
		"runner@billet-1ac84ff040e3:/work/acme/test$ echo BEGIN-abc",
		"== claude version: 2.1.331 (status 0)",
		"== agent session there:  (status 1)",
		"== agent pane pid dead status: pid=4557 dead=0 status=  (status 0)",
		"== runner processes: 7  (status 0)",
		"== agents running: 1 (status 0)",
		"== agent unit: result=success execmainstatus=0 activestate=active substate=exited  (status 0)",
		"== settle marker: 1796303999 owed  (status 0)",
		"== debug logs kept: 0  (status 0)",
		"Open https://claude.ai/oauth/authorize?code=true to sign in",
		"== runner processes: private conversation text (status 0)",
		"== agent unit: result=success token=abc (status 0)",
		"== agent unit: execmainstatus=privateconversation (status 0)",
		"== agent unit: activestate=somethingelse (status 0)",
		"== a label of its own: 1 (status 0)",
		"END-abc 0",
	}, "\n")

	got := diagnosisLines(out)

	for _, kept := range []string{"== claude version: 2.1.331 (status 0)", "== runner processes: 7 (status 0)",
		"== settle marker: 1796303999 owed (status 0)", "== debug logs kept: 0 (status 0)",
		"== agent unit: result=success execmainstatus=0 activestate=active substate=exited (status 0)"} {
		if !strings.Contains(got, kept+"\n") {
			t.Errorf("the diagnosis did not keep %q:\n%s", kept, got)
		}
	}

	for _, dropped := range []string{"BEGIN", "oauth", "private conversation", "token=", "a label of its own", "END-",
		"privateconversation", "somethingelse"} {
		if strings.Contains(got, dropped) {
			t.Errorf("the diagnosis logged %q:\n%s", dropped, got)
		}
	}

	if !strings.HasSuffix(got, "(8 other lines of the terminal not shown)") {
		t.Errorf("the diagnosis counted the other lines wrongly:\n%s", got)
	}
}
