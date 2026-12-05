//go:build linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/relayterm"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// ownersWriteAccess proves each owner under GitHub ids of their own, in one organisation,
// so two owners have two homes.
type ownersWriteAccess struct{ grantedWriteAccess }

// homeOwnerIDs are the GitHub user ids the suite's owners are proved under.
var homeOwnerIDs = map[string]int64{"octocat": 1001, "hubot": 1002}

func (ownersWriteAccess) ProveNewOwner(_ context.Context, owner, _, _ string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{User: homeOwnerIDs[owner], Organisation: 9919, Repository: 7777}, nil
}

// realHomes is the CephFS volume a real run keeps homes on, read from the environment
// ceph's own real homes test reads.
type realHomes struct {
	// cfg is the control plane's homes block, which provisions every home (#1157), and
	// network the public network each node's node.ceph.homes carries its guests to.
	cfg     config.CephFSHomesConfig
	network []string
	// admin is a keyring that may read any entity, for the test's own checks and its
	// cleanup's removal of the owners' homes.
	adminKeyring string
}

// requireRealHomes skips without a CephFS homes volume.
func requireRealHomes(t *testing.T) realHomes {
	t.Helper()

	conf := os.Getenv("BILLET_TEST_CEPHFS_CONF")
	if conf == "" {
		t.Skip("set BILLET_TEST_CEPHFS_CONF and the rest of the homes' variables to run this")
	}

	fs, group := os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP")

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(fs, group)
	}

	// THE KEYS' OBSERVER IS REQUIRED: without it no revocation, and no key left, is seen.
	if os.Getenv("BILLET_TEST_CEPHFS_ADMIN_KEYRING") == "" {
		t.Fatal("BILLET_TEST_CEPHFS_ADMIN_KEYRING must name a keyring that reads every entity, to observe the keys")
	}

	return realHomes{
		cfg: config.CephFSHomesConfig{ConfPath: conf, FS: fs, Group: group, User: user,
			KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"), Size: 100 * config.MiB},
		network:      strings.Fields(os.Getenv("BILLET_TEST_CEPHFS_NETWORK")),
		adminKeyring: os.Getenv("BILLET_TEST_CEPHFS_ADMIN_KEYRING"),
	}
}

// homeShell is a terminal in a workspace's guest, as the plane opens one: the runner
// account's login shell, through the relay a node serves.
type homeShell struct {
	stream io.ReadWriteCloser
	// secrets are what the test types that its diagnostics never print.
	secrets []string
}

// shown is text the test prints of what it typed or the guest printed, its secrets
// replaced.
func (g *homeShell) shown(text string) string {
	for _, secret := range g.secrets {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}

	return text
}

// openHomeShell opens a terminal in the guest of instance on p, waiting for its server.
func openHomeShell(t *testing.T, p provider.Provider, instance string) *homeShell {
	t.Helper()

	return openHomeShellIn(t, t.Context(), p, instance)
}

// openHomeShellIn is openHomeShell for as long as ctx lasts, which a cleanup chooses past
// the test's own context.
func openHomeShellIn(t *testing.T, ctx context.Context, p provider.Provider, instance string) *homeShell {
	t.Helper()

	sh, closeShell, err := openHomeShellErr(ctx, p, instance, 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(closeShell)

	return sh
}

// openHomeShellErr opens a terminal in the guest of instance on p, waiting at most wait
// for its server, and answers how to close it; it fails nothing, so a cleanup can try the
// next guest.
func openHomeShellErr(ctx context.Context, p provider.Provider, instance string, wait time.Duration) (*homeShell,
	func(), error,
) {
	fc, ok := p.(*firecracker.Provider)
	if !ok {
		return nil, nil, fmt.Errorf("the stack's provider is %T, not Firecracker's", p)
	}

	planeEnd, nodeEnd := net.Pipe()
	plane := mux.Open(ctx, planeEnd, mux.Options{})
	nodeSide := mux.Accept(ctx, nodeEnd, mux.Options{},
		func(ctx context.Context, _ []byte) (io.ReadWriteCloser, error) {
			return fc.DialGuest(ctx, instance, guestattach.Port)
		})

	closeShell := func() {
		_ = plane.Close()
		nodeSide.Wait()
	}

	deadline := time.Now().Add(wait)

	for {
		stream, err := plane.Open(ctx, []byte("terminal"))
		if err == nil {
			if err := relay.WriteFrame(stream, relay.KindResize, relay.ResizePayload(50, 200)); err != nil {
				closeShell()

				return nil, nil, fmt.Errorf("size the terminal: %w", err)
			}

			return &homeShell{stream: stream}, closeShell, nil
		}

		if time.Now().After(deadline) || ctx.Err() != nil {
			closeShell()

			return nil, nil, fmt.Errorf("the guest's terminal never answered: %w", err)
		}

		time.Sleep(2 * time.Second)
	}
}

// run types a command into the shell and answers what it printed between two markers,
// its secrets replaced, and its exit status as the shell said it.
func (g *homeShell) run(t *testing.T, command string) (string, string) {
	t.Helper()

	out, status, err := g.runErr(command)
	if err != nil {
		t.Fatal(err)
	}

	return out, status
}

// runErr is run, failing nothing, for a cleanup that tries the next guest.
func (g *homeShell) runErr(command string) (string, string, error) {
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", err
	}

	begin, end := "BEGIN-"+hex.EncodeToString(nonce), "END-"+hex.EncodeToString(nonce)
	line := "echo " + begin + "; ( " + command + " ) 2>&1; echo " + end + " $?\n"

	// THE END MARKER AS THE COMMAND PRINTS IT: the marker, a space, its status in digits and the
	// line's end. The terminal's echo of the typed line carries `$?` there instead, and a line
	// the editor wraps at that place is echoed `$\r$?`, which a check for `$?` alone read as
	// the end (measured, #1339's real run, 2026-12-05).
	ended := regexp.MustCompile(regexp.QuoteMeta(end) + ` ([0-9]+)\r?\n`)

	if err := relay.WriteFrame(g.stream, relay.KindData, []byte(line)); err != nil {
		return "", "", fmt.Errorf("type into the terminal: %w", err)
	}

	var seen bytes.Buffer

	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			f, err := relay.ReadFrame(g.stream)
			if err != nil {
				return
			}

			if f.Kind != relay.KindData {
				continue
			}

			seen.Write(f.Payload)

			// THE COMMAND'S OWN OUTPUT ENDS WITH THE END MARKER AND ITS STATUS in digits, which
			// the typed command's echo never carries.
			if ended.Match(seen.Bytes()) {
				return
			}
		}
	}()

	// THE BUFFER IS THE READER'S UNTIL IT RETURNS: on a timeout the stream is closed first,
	// which ends the reader, and only then is what it saw read.
	timer := time.NewTimer(3 * time.Minute)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		_ = g.stream.Close()
		<-done

		return "", "", fmt.Errorf("%q never finished in the guest; it printed:\n%s", g.shown(command),
			g.shown(seen.String()))
	}

	out := strings.ReplaceAll(seen.String(), "\r", "")

	from := strings.LastIndex(out, begin+"\n")
	loc := ended.FindStringSubmatchIndex(out)

	if from < 0 || loc == nil || loc[0] < from {
		return "", "", fmt.Errorf("could not read %q's output from:\n%s", g.shown(command), g.shown(out))
	}

	return g.shown(strings.TrimSpace(out[from+len(begin)+1 : loc[0]])), out[loc[2]:loc[3]], nil
}

// A WORKSPACE OWNER'S HOME, THROUGH THE CONTROL PLANE, ON A REAL FIRECRACKER HOST (#513's
// done-when): two owners' workspaces each start with their own home, mounted by their own
// guest's kernel client; guest root in one is refused the other's home through the
// filesystem and through objects, holding its own key; two workspaces of one owner share
// one home; and destroying one revokes its own key and leaves the other's mount.
//
// It skips wherever requireRealWorkspaceHost and requireRealHomes do. Its golden's image
// must carry this billet's agent and receiver (barrier revision 4), tmux and, for the
// RADOS half, the ceph client; BILLET_TEST_CEPHFS_ADMIN_KEYRING lets it read the keys
// back. Every image, volume, jail and key it makes is named for it and removed.
func TestRealFirecrackerWorkspacesMountTheirOwnersHomesAndNoOneElses(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}
	homes := requireRealHomes(t)

	var (
		current  provider.Provider
		computes []string
		volumes  []string
		golden   workspace.Golden
		// given pairs each compute with its owner, for a cleanup that revokes what a test
		// ended by a failure left given.
		given       = map[string]agentauth.Owner{}
		provisioner *ceph.Homes
	)

	// The owners by GitHub login, as the fake GitHub proves them.
	logins := map[string]agentauth.Owner{"octocat": {Org: 9919, User: 1001}, "hubot": {Org: 9919, User: 1002}}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		// settled is each compute whose VMM is proved gone and whose key is revoked: an owner's
		// home is removed only once every compute of theirs is.
		settled := map[string]bool{}

		for _, c := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(c)); err != nil {
					t.Logf("cleanup: destroy %s: %v", c, err)
				}

				// ITS KEY REVOKED ONLY ONCE ITS VMM IS PROVED GONE, by the provider's own answer
				// that it is not there, as its node would; one its node already revoked answers
				// absent.
				_, found, err := current.Find(ctx, provider.InstanceName(c))
				if owner, ok := given[c]; ok && provisioner != nil && err == nil && !found {
					if err := provisioner.Revoke(ctx, owner, c); err != nil {
						t.Logf("cleanup: revoke %s's key: %v", c, err)
					} else {
						settled[c] = true
					}
				} else if ok {
					t.Logf("cleanup: %s's key is left, its VMM not proved gone (found %v, %v)", c, found, err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		for _, v := range volumes {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+v)
			env.purgeTrashed(t, ctx, v)
		}

		// THE OWNERS' HOMES, made for this test, removed with the admin's keyring once every
		// VMM of theirs is gone: the conversations and any login a hold made in them go too.
		if provisioner != nil {
			names := map[string]bool{}
			for c, owner := range given {
				name := provisioner.Name(owner)
				if _, seen := names[name]; !seen {
					names[name] = true
				}

				names[name] = names[name] && settled[c]
			}

			for name, removable := range names {
				if !removable {
					t.Errorf("cleanup: the home %s is left: a VMM of its owner is not proved gone, or its key "+
						"not revoked", name)

					continue
				}

				out, err := exec.CommandContext(ctx, "ceph", "--conf", homes.cfg.ConfPath, "--keyring",
					homes.adminKeyring, "fs", "subvolume", "rm", homes.cfg.FS, name, "--group_name",
					homes.cfg.Group, "--force").CombinedOutput()
				if err != nil {
					t.Errorf("cleanup: remove the home %s: %v: %s", name, err, bytes.TrimSpace(out))
				}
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
				// THE AGENT'S VENDOR, as code.claude.com/docs/en/network-config lists it (read
				// 2026-12-02): without it the agent exits as it starts.
				// AND THE AWS CLI'S SIGN-IN SERVICE, whose cache the home persists (#1339).
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: append([]string{"example.com",
					"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com"}, awsSSOHosts...)}},
				Homes: &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &homes.cfg,
					Persist: []string{persistedEntry}},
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

	waitUntilWithin(t, time.Minute, "the node's fingerprint", func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	create := func(owner, name string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: owner, Organisation: "acme", Repository: "acme/test", Name: name, GoldenID: golden.ID, By: owner,
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)
		given[ws.CurrentCompute] = logins[owner]

		return ws
	}

	a, b, a2 := create("octocat", "home-a"), create("hubot", "home-b"), create("octocat", "home-a2")

	for _, ws := range []workspace.Workspace{a, b, a2} {
		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.Name+" to run", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
		})
	}

	shells := map[string]*homeShell{}
	for _, ws := range []workspace.Workspace{a, b, a2} {
		shells[ws.Name] = openHomeShell(t, s.provider, provider.InstanceName(workspaceIn(t, s, ws.ID).CurrentCompute))
	}

	// EACH GUEST MOUNTED A HOME WITH ITS OWN KERNEL CLIENT, the owner's subvolume, under the
	// key made for its own compute.
	owners := map[string]agentauth.Owner{
		"home-a": {Org: 9919, User: 1001}, "home-b": {Org: 9919, User: 1002}, "home-a2": {Org: 9919, User: 1001},
	}

	for name, sh := range shells {
		out, status := sh.run(t, "stat -f -c %T /var/lib/billet/home && grep ' /var/lib/billet/home ceph ' /proc/mounts")
		if status != "0" || !strings.HasPrefix(out, "ceph") {
			t.Fatalf("%s's guest has no CephFS home mounted (%s): %s", name, status, out)
		}

		want := provisioner.Name(owners[name])
		if !strings.Contains(out, want) {
			t.Errorf("%s's guest mounted another home than its owner's %s: %s", name, want, out)
		}

		t.Logf("%s's guest mounts: %s", name, out)

		for _, dir := range []string{"claude", "codex"} {
			out, status := sh.run(t, "stat -c '%U %a' /var/lib/billet/home/"+dir)
			if status != "0" || out != "runner 700" {
				t.Errorf("%s's %s directory is %q (%s), want the runner's, 0700", name, dir, out, status)
			}
		}
	}

	// ONE OWNER'S TWO WORKSPACES SHARE ONE HOME; THE OTHER OWNER'S IS ANOTHER.
	if _, status := shells["home-a"].run(t, "echo from-a > /var/lib/billet/home/claude/probe"); status != "0" {
		t.Fatalf("the runner in home-a cannot write its home (%s)", status)
	}

	if out, _ := shells["home-a2"].run(t, "cat /var/lib/billet/home/claude/probe"); out != "from-a" {
		t.Errorf("the owner's second workspace reads %q from the shared home, want from-a", out)
	}

	// BY THE FILESYSTEM'S OWN ANSWER, so a home B could not read at all is not taken for one
	// holding nothing of A's.
	if out, status := shells["home-b"].run(t, "cat /var/lib/billet/home/claude/probe"); status == "0" ||
		!strings.Contains(out, "No such file or directory") {
		t.Errorf("another owner's workspace reads the first owner's home, or cannot tell (%s): %q", status, out)
	}

	// A TOOL'S SIGN-IN IN ONE WORKSPACE IS IN ITS OWNER'S OTHER, THROUGH THE HOME, AND NOT IN
	// ANOTHER OWNER'S (#1339): each start linked ~/.aws/sso into its own home. The marker is
	// this run's own, so nothing an earlier run left answers for it.
	signed := signInThroughTheHome(t, "home-a", shells["home-a"], "persisted-"+nonce(t))
	seesTheSignIn(t, "home-a2", shells["home-a2"], signed)
	seesNoSignIn(t, "home-b", shells["home-b"], signed)

	// AND IN THE OWNER'S NEXT WORKSPACE, STARTED ONLY NOW: its start links ~/.aws/sso again,
	// and what the first signed in is still there, so no start empties the home's directory.
	a3 := create("octocat", "home-a3")

	waitUntilWithin(t, 5*time.Minute, "workspace home-a3 to run", func() bool {
		return workspaceIn(t, s, a3.ID).State == workspace.StateRunning
	})

	seesTheSignIn(t, "home-a3", openHomeShell(t, s.provider,
		provider.InstanceName(workspaceIn(t, s, a3.ID).CurrentCompute)), signed)

	for name, ws := range map[string]workspace.Workspace{"home-a": a, "home-a2": a2, "home-b": b, "home-a3": a3} {
		if got := workspaceIn(t, s, ws.ID).HomePersistRefusal; got != "" {
			t.Errorf("%s records its home persisting nothing (%s)", name, got)
		}
	}

	// GUEST ROOT IN A, HOLDING A'S OWN KEY, IS REFUSED B'S HOME through the filesystem and
	// through objects, and given A's: the control proves the command and the key work.
	computeA := workspaceIn(t, s, a.ID).CurrentCompute
	if entity := provisioner.Entity(provisioner.Name(owners["home-a"]), computeA); !keyThere(t, homes, entity) {
		t.Fatalf("A's key, client.%s, is not there", entity)
	}

	keyA, err := provisioner.Ensure(t.Context(), owners["home-a"], computeA)
	if err != nil {
		t.Fatalf("read A's key back: %v", err)
	}

	// A'S KEY IS TYPED INTO A'S GUEST BELOW, and never printed by what fails there.
	shells["home-a"].secrets = append(shells["home-a"].secrets, keyA.Key.Reveal())

	pathB := homePath(t, homes, provisioner, owners["home-b"], workspaceIn(t, s, b.ID).CurrentCompute)

	monitors := make([]string, 0, len(keyA.Monitors))
	for _, m := range keyA.Monitors {
		monitors = append(monitors, m.String())
	}

	mountAs := func(path, target string) string {
		return "sudo mkdir -p " + target + " && sudo mount -t ceph '" + keyA.Entity + "@" + keyA.FSID + "." + keyA.FS +
			"=" + path + "' " + target + " -o mon_addr=" + strings.Join(monitors, "/") + ",secret=" +
			keyA.Key.Reveal() + ",ms_mode=secure,noshare"
	}

	if out, status := shells["home-a"].run(t, mountAs(keyA.Path, "/mnt/own")+" && sudo umount /mnt/own"); status != "0" {
		t.Fatalf("guest root in A could not mount A's own home with A's key, so the refusal below proves nothing (%s): %s",
			status, out)
	}

	// REFUSED BY ITS AUTHORISATION, the kernel client's EACCES, never another failure: a
	// mountpoint not made or a monitor not reached refuses too, and proves nothing.
	if out, status := shells["home-a"].run(t, mountAs(pathB, "/mnt/other")); status == "0" {
		t.Errorf("guest root in A mounted B's home with A's key: %s", out)
	} else if !strings.Contains(out, "mount error 13 = Permission denied") {
		t.Errorf("guest root in A, mounting B's home with A's key, was not refused its authorisation (%s): %s",
			status, out)
	} else {
		t.Logf("guest root in A, mounting B's home with A's key: %s (status %s)", out, status)
	}

	nsB := homeNamespace(t, provisioner, owners["home-b"])
	pool := homeDataPool(t, provisioner)

	radosAs := "rados -m " + strings.Join(monitors, ",") + " --id " + keyA.Entity + " --key " + keyA.Key.Reveal() +
		" -p " + pool

	if out, status := shells["home-a"].run(t, "command -v rados"); status != "0" {
		t.Logf("the guest image carries no rados (%s), so the objects half is left to TestAnOwnersHomeIsClosedToAnotherOwner",
			out)
	} else {
		if out, status := shells["home-a"].run(t, radosAs+" -N "+homeNamespace(t, provisioner, owners["home-a"])+" ls"); status != "0" {
			t.Fatalf("guest root in A cannot list its own objects, so the refusal below proves nothing (%s): %s", status, out)
		}

		for what, args := range map[string]string{"list B's objects": " -N " + nsB + " ls",
			"write into B's namespace": " -N " + nsB + " put x /etc/hostname", "list every namespace": " --all ls"} {
			out, status := shells["home-a"].run(t, radosAs+args)
			if status == "0" || !strings.Contains(out, "Operation not permitted") {
				t.Errorf("guest root in A could %s with A's key (%s): %s", what, status, out)
			}
		}
	}

	// THE CODING AGENT STARTED IN A, where the image carries it: its session on its own tmux
	// server, from its own unit, alive after the guest's agent has exited, its configuration
	// in the home.
	if _, status := shells["home-a"].run(t, "test -f /usr/local/bin/claude && test -x /usr/local/bin/claude"); status != "0" {
		t.Log("the golden carries no claude-code component, so no coding agent is asked of it")
	} else {
		// AS THE RUNNER ACCOUNT, whose server it is, on the agent's own socket.
		const session = "sudo -u runner tmux -S /run/billet/agent/tmux.sock"

		// THE SESSION, OR THE GUEST'S OWN ACCOUNT OF WHY NOT: its journal for the agent's two
		// units, a test's diagnostic, read only when the session never came.
		up := false
		for deadline := time.Now().Add(2 * time.Minute); !up && time.Now().Before(deadline); {
			_, status := shells["home-a"].run(t, session+" has-session -t =billet-agent")
			if up = status == "0"; !up {
				time.Sleep(3 * time.Second)
			}
		}

		if !up {
			out, _ := shells["home-a"].run(t, "sudo journalctl --no-pager -o cat -u billet-agent.service "+
				"-u billet-guest-coding-agent.service | grep -v secret | tail -40; systemctl status --no-pager "+
				"billet-guest-coding-agent.service | head -15; sudo cat /run/billet/agent-start.json")
			// AND WHAT THE AGENT ITSELF SAYS AS IT ENDS, run as the start runs it, on a terminal.
			said, _ := shells["home-a"].run(t, "sudo -u runner env -i HOME=/home/runner LANG=C.UTF-8 "+
				"PATH=/usr/local/bin:/usr/bin:/bin DISABLE_AUTOUPDATER=1 CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude "+
				"tmux -S /tmp/u7diag.sock new-session -d -s d -c /work/acme/test "+
				"'/usr/local/bin/claude --remote-control probe; echo exit=$? > /tmp/u7diag.exit; sleep 120'; sleep 15; "+
				"echo status: $(cat /tmp/u7diag.exit 2>/dev/null || echo still-running); "+
				"sudo -u runner tmux -S /tmp/u7diag.sock capture-pane -p -t d | grep -v '^\\s*$' | tail -25; "+
				"infocmp tmux-256color >/dev/null 2>&1 && echo terminfo: tmux-256color present || echo terminfo: tmux-256color missing")
			t.Fatalf("home-a's coding agent never ran in its own tmux session; the guest's journal says:\n%s\n"+
				"and the agent, run by hand, says:\n%s", out, said)
		}

		// THE UNIT DONE STARTING: its start watches the session for ten seconds before it
		// returns, and the session is there meanwhile.
		waitUntilWithin(t, time.Minute, "the coding agent's unit to finish starting", func() bool {
			out, _ := shells["home-a"].run(t, "systemctl is-active billet-guest-coding-agent.service")

			return strings.TrimSpace(out) == "active"
		})

		// THE GUEST'S AGENT HAS EXITED, AND THE SESSION OUTLIVED IT, its server in the coding
		// agent's own unit's cgroup: the very thing a server left in the agent's would not.
		if out, status := shells["home-a"].run(t, "systemctl is-active billet-agent.service; "+
			"systemctl is-active billet-guest-coding-agent.service; "+
			"grep -c billet-guest-coding-agent.service /proc/$("+session+" display -p '#{pid}')/cgroup"); status != "0" ||
			!slices.Equal(strings.Fields(out), []string{"inactive", "active", "1"}) {
			t.Errorf("the coding agent's server is not its own unit's after the guest's agent exited (%s): %s", status, out)
		}

		if out, status := shells["home-a"].run(t, "sudo cat /proc/$("+session+" list-panes -t =billet-agent -F "+
			"'#{pane_pid}')/environ | tr '\\0' '\\n' | grep -E -x "+
			"'CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude|CODEX_HOME=/home/runner/.codex' | wc -l"); status != "0" ||
			strings.TrimSpace(out) != "2" {
			t.Errorf("home-a's coding agent does not have the agents' layout in its environment (%s): %s", status, out)
		}

		// CLAUDE ITSELF, under Remote Control by the workspace's name: not merely something
		// long-lived in the pane with the same environment. THE PANE RUNS BILLET'S EXEC (#1391),
		// which records how the agent ended, and the agent is its one child.
		// EXACT ARGUMENTS, one a line: home-a2, the owner's other workspace, is not home-a.
		out, status := shells["home-a"].run(t, "pane=$("+session+" list-panes -t =billet-agent -F '#{pane_pid}'); "+
			"[ \"$(sudo readlink /proc/$pane/exe)\" = /usr/libexec/billet/billet ] && pid=$(pgrep -o -P \"$pane\") && "+
			"sudo readlink /proc/$pid/exe && sudo cat /proc/$pid/cmdline | tr '\\0' '\\n'")
		lines := strings.Split(strings.TrimSpace(out), "\n")

		named := false
		for i := 1; i+1 < len(lines); i++ {
			named = named || (strings.TrimSpace(lines[i]) == "--remote-control" && strings.TrimSpace(lines[i+1]) == "home-a")
		}

		if status != "0" || len(lines) == 0 || strings.TrimSpace(lines[0]) != "/usr/local/bin/claude" || !named {
			t.Errorf("home-a's pane does not run the coding agent under its workspace's name (%s): %q", status, lines)
		}

		if out, status := shells["home-a"].run(t, "readlink /home/runner/.codex/auth.json /home/runner/.codex/config.toml"); status != "0" ||
			!slices.Equal(strings.Fields(out), []string{"/var/lib/billet/home/codex/auth.json",
				"/var/lib/billet/home/codex/config.toml"}) {
			t.Errorf("Codex's local home is not linked into the owner's home (%s): %s", status, out)
		}
	}

	// EVERY COMPUTE'S KEY IS THERE BEFORE ITS DESTROY, read by the client that reads its
	// absence after, so an absence is the revoke's and not that client's.
	entities := map[string]string{}

	// Each entity is named, never ensured: Ensure would make the key it is asked about.
	for _, ws := range []workspace.Workspace{a, b, a2} {
		compute := workspaceIn(t, s, ws.ID).CurrentCompute
		entities[ws.ID] = provisioner.Entity(provisioner.Name(given[compute]), compute)

		if !keyThere(t, homes, entities[ws.ID]) {
			t.Fatalf("%s's key, client.%s, is not there before its destroy", ws.Name, entities[ws.ID])
		}
	}

	// WHAT A WROTE TO THE HOME AND NEVER SYNCED IS THERE ONCE ITS VMM IS STOPPED (#1316): one
	// file written and closed, and one still held open by a writer, as the coding agent holds
	// its transcript, each with nothing synced. Its size and hash, read in A's guest now, are
	// what A2 must read after A's destroy.
	const flushDir = "/var/lib/billet/home/claude/flush-probe"

	written, status := shells["home-a"].run(t, "set -o pipefail; sudo -u runner sh -c 'mkdir -p "+flushDir+
		" && head -c 400000 /dev/urandom >"+flushDir+"/closed && "+
		"( exec 3>>"+flushDir+"/open; head -c 300000 /dev/urandom >&3; exec sleep 3600 ) >/dev/null 2>&1 &' && "+
		"sleep 2 && cd "+flushDir+" && for f in closed open; do printf '%s %s ' \"$(stat -c %s $f)\" "+
		"\"$(sha256sum <$f | cut -c1-64)\"; done")
	if status != "0" || len(strings.Fields(written)) != 4 {
		t.Fatalf("A could not write its flush probe (%s): %q", status, written)
	}

	t.Logf("MEASURED: A wrote, unsynced (size sha, closed then open): %s", written)

	// DESTROYING A REVOKES A'S COMPUTE'S KEY AND NOTHING ELSE: A2's mount still writes. THE
	// CONTROL PLANE REVOKES IT (#1157, #1214), once the destroy proved its VMM gone, and
	// records it revoked.
	aCompute := workspaceIn(t, s, a.ID).CurrentCompute

	if err := ctl.Request(t.Context(), a.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	waitUntilWithin(t, 3*time.Minute, "workspace home-a to be destroyed", func() bool {
		return workspaceIn(t, s, a.ID).State == workspace.StateDestroyed
	})

	destroyed := time.Now()

	// A2 READS EXACTLY WHAT A WROTE, as a resume in a new workspace would, at once: the size
	// and hash of both files. What it read until then is measured, every few seconds, for at
	// most six minutes (past the MDS's eviction of A's session, which may recover a size).
	readBack := func() string {
		out, _ := shells["home-a2"].run(t, "cd "+flushDir+" && for f in closed open; do printf '%s %s ' "+
			"\"$(stat -c %s $f)\" \"$(sha256sum <$f | cut -c1-64)\"; done")

		return strings.TrimSpace(out)
	}

	first := readBack()
	t.Logf("MEASURED: A2 read at once after A's destroy: %s", first)

	if first != strings.TrimSpace(written) {
		for time.Since(destroyed) < 6*time.Minute {
			time.Sleep(10 * time.Second)

			if got := readBack(); got == strings.TrimSpace(written) {
				t.Logf("MEASURED: A2 read A's writes whole %s after A's destroy", time.Since(destroyed).Round(time.Second))

				break
			}
		}

		t.Errorf("A's unsynced writes were not in the home when its VMM was stopped: A wrote %q, A2 read %q at once",
			written, first)
	}

	waitUntilWithin(t, time.Minute, "A's compute's key, client."+entities[a.ID]+", to be revoked", func() bool {
		return !keyThere(t, homes, entities[a.ID]) && keysRevoked(t, s, aCompute)
	})

	for _, ws := range []workspace.Workspace{b, a2} {
		if !keyThere(t, homes, entities[ws.ID]) {
			t.Errorf("destroying A revoked %s's key, client.%s", ws.Name, entities[ws.ID])
		}
	}

	if _, status := shells["home-a2"].run(t, "echo after > /var/lib/billet/home/claude/probe2 && sync -f "+
		"/var/lib/billet/home/claude/probe2"); status != "0" {
		t.Errorf("revoking A's key cut the owner's other workspace's home (%s)", status)
	}

	holdForLogin(t, s.provider, provider.InstanceName(workspaceIn(t, s, a2.ID).CurrentCompute))

	// THE OTHER TWO DESTROYED AS A IS, through the controller while it runs, so each compute's
	// key is revoked by the control plane rather than left to the cluster's teardown.
	remaining := []workspace.Workspace{b, a2}

	for i, ws := range []struct {
		id, owner string
	}{{b.ID, "hubot"}, {a2.ID, "octocat"}} {
		compute := workspaceIn(t, s, ws.id).CurrentCompute

		if err := ctl.Request(t.Context(), ws.id, workspace.RequestDestroy, ws.owner); err != nil {
			t.Fatalf("request destroy: %v", err)
		}

		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.id+" to be destroyed", func() bool {
			return workspaceIn(t, s, ws.id).State == workspace.StateDestroyed
		})

		waitUntilWithin(t, time.Minute, "workspace "+ws.id+"'s key, client."+entities[ws.id]+", to be revoked",
			func() bool { return !keyThere(t, homes, entities[ws.id]) && keysRevoked(t, s, compute) })

		// AND ONLY ITS OWN: every workspace not yet destroyed keeps its key.
		for _, other := range remaining[i+1:] {
			if !keyThere(t, homes, entities[other.ID]) {
				t.Errorf("destroying %s revoked %s's key, client.%s", ws.id, other.Name, entities[other.ID])
			}
		}
	}
}

// keysRevoked reports whether the ledger records every place compute's key was owed at
// revoked, and at least one.
func keysRevoked(t *testing.T, s *stack, compute string) bool {
	t.Helper()

	homes, err := s.alloc.ComputeHomes(t.Context(), compute)
	if err != nil {
		t.Fatalf("ComputeHomes: %v", err)
	}

	for i := range homes {
		if !homes[i].Revoked {
			return false
		}
	}

	return len(homes) > 0
}

// keyThere reports whether the cluster holds entity's key, read with the admin's keyring:
// there, or ENOENT; anything else could not tell, and fails the test. It prints nothing of
// what ceph printed, which holds the key when it is there.
func keyThere(t *testing.T, homes realHomes, entity string) bool {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "ceph", "--conf", homes.cfg.ConfPath, "--keyring",
		homes.adminKeyring, "auth", "get", "client."+entity).CombinedOutput()

	switch {
	case err == nil:
		return true
	case bytes.Contains(out, []byte("ENOENT")):
		return false
	}

	t.Fatalf("could not tell whether client.%s's key is there: %v", entity, err)

	return false
}

// holdForLogin, where BILLET_TEST_LOGIN_HOLD names a duration and this test runs on a
// terminal, hands that terminal to the coding agent's own tmux session in instance's guest
// for that long or until it is detached: a person signs the owner's home into claude.ai
// with /login there (#1151), which no test can do for them, and the workspace's session
// then shows in their claude.ai/code list under its name.
func holdForLogin(t *testing.T, p provider.Provider, instance string) {
	t.Helper()

	hold, err := time.ParseDuration(os.Getenv("BILLET_TEST_LOGIN_HOLD"))
	if err != nil || hold <= 0 {
		return
	}

	holdTerminal(t, p, instance, hold)
}

// holdTerminal hands this test's terminal to the coding agent's own tmux session in
// instance's guest for at most hold, or until it is detached.
func holdTerminal(t *testing.T, p provider.Provider, instance string, hold time.Duration) {
	t.Helper()

	shell := openHomeShell(t, p, instance)
	if err := relay.WriteFrame(shell.stream, relay.KindData, []byte(
		"exec sudo -u runner tmux -S /run/billet/agent/tmux.sock attach -t =billet-agent\n")); err != nil {
		t.Fatalf("attach to the agent's session: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), hold)
	defer cancel()

	t.Logf("holding %s for the owner's /login in the agent's session (detach with ctrl-b d to end it)", hold)

	in := ownerKeys().hold()
	defer in.end()

	// THE TERMINAL IS THE OWNER'S, RAW AND SIZED, while what is typed comes through the
	// run's one reader.
	status, err := relayterm.Terminal(ctx, os.Stdin, in, os.Stdout, shell.stream)
	t.Logf("the owner's terminal ended: status %d, %v", status, err)
}

// keys is the one reader of the owner's terminal for every hold of a run: a read of a
// terminal cannot be interrupted, so a hold that ended would otherwise keep a reader that
// takes the next hold's first keystrokes and loses them on its closed stream.
type keys struct {
	typed chan []byte

	// reading is held by one hold's Read at a time, from its first check to its return, so
	// a chunk an ended hold took is in pending before the next hold looks.
	reading sync.Mutex

	// pending is what a hold took after it ended, for the next.
	mu      sync.Mutex
	pending [][]byte
}

var (
	ownerKeysOnce sync.Once
	theOwnerKeys  *keys
)

// ownerKeys is the run's reader of standard input, begun at the first hold.
func ownerKeys() *keys {
	ownerKeysOnce.Do(func() {
		theOwnerKeys = &keys{typed: make(chan []byte)}

		go func() {
			buf := make([]byte, 4096)

			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					theOwnerKeys.typed <- append([]byte(nil), buf[:n]...)
				}

				if err != nil {
					close(theOwnerKeys.typed)

					return
				}
			}
		}()
	})

	return theOwnerKeys
}

// hold is one hold's input: what the owner types until the hold ends.
func (k *keys) hold() *heldKeys { return &heldKeys{keys: k, done: make(chan struct{})} }

type heldKeys struct {
	keys *keys
	done chan struct{}
	once sync.Once
}

func (h *heldKeys) Read(p []byte) (int, error) {
	h.keys.reading.Lock()
	defer h.keys.reading.Unlock()

	// A READ BEGUN ONCE THE HOLD ENDED takes nothing, and one begun before takes first what
	// an ended hold left.
	select {
	case <-h.done:
		return 0, io.EOF
	default:
	}

	h.keys.mu.Lock()
	if len(h.keys.pending) > 0 {
		chunk := h.keys.pending[0]
		h.keys.pending = h.keys.pending[1:]
		h.keys.mu.Unlock()

		return copy(p, chunk), nil
	}
	h.keys.mu.Unlock()

	select {
	case chunk, open := <-h.keys.typed:
		if !open {
			return 0, io.EOF
		}

		// A CHUNK TAKEN AS THE HOLD ENDED is the next hold's.
		select {
		case <-h.done:
			h.keys.mu.Lock()
			h.keys.pending = append(h.keys.pending, chunk)
			h.keys.mu.Unlock()

			return 0, io.EOF
		default:
		}

		// A HOLD'S READ IS ONE CHUNK, read whole: a chunk longer than p is cut, as a
		// terminal's keystrokes never are.
		return copy(p, chunk), nil
	case <-h.done:
		return 0, io.EOF
	}
}

// end stops the hold taking what is typed, so the next hold has it.
func (h *heldKeys) end() { h.once.Do(func() { close(h.done) }) }

// homePath is the path of owner's home, as Ensure reads it back for compute's key.
func homePath(t *testing.T, homes realHomes, h *ceph.Homes, owner agentauth.Owner, compute string) string {
	t.Helper()

	// THERE ALREADY, read without changing anything: Ensure would make a key revoked too
	// soon, and hide the revocation.
	if entity := h.Entity(h.Name(owner), compute); !keyThere(t, homes, entity) {
		t.Fatalf("client.%s's key is not there", entity)
	}

	home, err := h.Ensure(t.Context(), owner, compute)
	if err != nil {
		t.Fatalf("read a home back: %v", err)
	}

	return home.Path
}

// homeNamespace is owner's home's RADOS namespace: its group and name, which billet holds
// it to (fsvolumens__<group>_<name>).
func homeNamespace(t *testing.T, h *ceph.Homes, owner agentauth.Owner) string {
	t.Helper()

	return "fsvolumens__" + os.Getenv("BILLET_TEST_CEPHFS_GROUP") + "_" + h.Name(owner)
}

// homeDataPool is the homes volume's data pool, as its operator named it.
func homeDataPool(t *testing.T, _ *ceph.Homes) string {
	t.Helper()

	pool := os.Getenv("BILLET_TEST_CEPHFS_DATA_POOL")
	if pool == "" {
		pool = "cephfs." + os.Getenv("BILLET_TEST_CEPHFS_FS") + ".data"
	}

	return pool
}

// withNodeHomes gives the wire stack's node the home backends build makes over the
// stack's deployment.
func withNodeHomes(build func(t *testing.T, deployment string) map[string]node.HomeAttacher) stackOpt {
	return func(c *stackConfig) { c.homes = build }
}
