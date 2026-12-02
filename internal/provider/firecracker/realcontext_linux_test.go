//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// A SIGN-IN SAVED BY ONE BROWSER SESSION IS PRESENT IN THE NEXT, ON ANOTHER FORK (#1023).
//
// One browser golden is captured, as TestRealFirecrackerRunsABrowserSession captures it,
// and two sessions are restored from it one after the other. The first starts learning
// the guest's fields, loads a page from the network and signs in to it (a persistent
// cookie and a localStorage entry, which is what a site's sign-in leaves), and is stopped
// with a save: the engine's pack of its profile, what a node spools and the control plane
// seals. The second is a fork of its own, started from that pack with the first's whole
// verified identity, learning nothing, as a context's pinned session is; it loads the page
// again and finds the sign-in. Each step's time and the pack's size are logged beside
// docs/reference/records/browser-contexts.md.
//
// It runs in process and touches only its own guests: it never reconciles, sweeps or
// lists another's. It skips as TestRealFirecrackerRunsABrowserSession does, and on a host
// that runs workspaces: a session's restore makes the host's workspace rules again, for
// its own address range alone, which would cut a running workspace's outbound traffic.
func TestRealFirecrackerKeepsASignInAcrossSessions(t *testing.T) {
	env, pool := requireRealBrowserHost(t)

	p, snapshot, evidence := newRealBrowserGolden(t.Context(), t, env, pool, "selftest-context-")

	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		t.Fatal(err)
	}

	signIn := hex.EncodeToString(token)

	// THE FIRST SESSION SIGNS IN, AND IS SAVED.
	first := restoreRealSession(t.Context(), t, p, env, snapshot, evidence)

	chosen := guestbrowser.Identity{
		Locale: "fr-FR", Languages: []string{"fr-FR", "fr"}, Timezone: "Europe/Paris",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1,
	}

	var learned guestbrowser.Started

	realEngineCall(t.Context(), t, p, first.name, first.session, func(conn net.Conn) error {
		var err error
		learned, err = guestbrowser.StartLearning(t.Context(), conn, chosen, nil, 0)

		return err
	})

	page := first.page(t, p)
	page.eval(t, "document.cookie = 'billet_signin="+signIn+"; max-age=86400; secure; samesite=lax'; "+
		"localStorage.setItem('billet_signin', '"+signIn+"'); document.cookie")
	page.close()

	var (
		pack  bytes.Buffer
		saved int64
	)

	saving := time.Now()

	realEngineCall(t.Context(), t, p, first.name, first.session, func(conn net.Conn) error {
		var err error
		saved, err = guestbrowser.Stop(t.Context(), conn, learned.Launch, true, &pack)

		return err
	})

	digest := sha256.Sum256(pack.Bytes())

	t.Logf("the first session's profile was saved in %s: %d bytes, sha256 %x", time.Since(saving).Round(
		time.Millisecond), saved, digest)

	if saved != int64(pack.Len()) || saved == 0 {
		t.Fatalf("the save said %d bytes and wrote %d", saved, pack.Len())
	}

	first.destroy(t, p)

	// THE SECOND, ANOTHER FORK, STARTS FROM THE PACK WITH THE PINNED IDENTITY WHOLE.
	second := restoreRealSession(t.Context(), t, p, env, snapshot, evidence)

	var restored guestbrowser.Started

	restoring := time.Now()

	realEngineCall(t.Context(), t, p, second.name, second.session, func(conn net.Conn) error {
		var err error
		restored, err = guestbrowser.Start(t.Context(), conn, learned.Identity, bytes.NewReader(pack.Bytes()),
			int64(pack.Len()))

		return err
	})

	t.Logf("the second session started from the pack in %s", time.Since(restoring).Round(time.Millisecond))

	if restored.Product != learned.Product {
		t.Errorf("the second session started %s, want the first's %s", restored.Product, learned.Product)
	}

	// WHAT THE PAGE READS, never what the start was sent: a start that learns nothing answers
	// the identity it was given.
	page = second.page(t, p)
	cookie := page.eval(t, "document.cookie")
	stored := page.eval(t, "localStorage.getItem('billet_signin') || ''")
	locale := page.eval(t, "navigator.language + ' ' + Intl.DateTimeFormat().resolvedOptions().timeZone")
	agent := page.eval(t, "navigator.userAgent")
	renderer := page.eval(t, "(() => { const gl = document.createElement('canvas').getContext('webgl'); "+
		"const info = gl && gl.getExtension('WEBGL_debug_renderer_info'); "+
		"return info ? gl.getParameter(info.UNMASKED_RENDERER_WEBGL) : ''; })()")
	page.close()

	if agent != learned.Identity.UserAgent || renderer != learned.Identity.WebGLRenderer {
		t.Errorf("the second session's page reads %q and %q, want the first's learned %q and %q", agent, renderer,
			learned.Identity.UserAgent, learned.Identity.WebGLRenderer)
	}

	if !strings.Contains(cookie, "billet_signin="+signIn) {
		t.Errorf("the second session's cookie is %q, want the first's sign-in", cookie)
	}

	if stored != signIn {
		t.Errorf("the second session's localStorage holds %q, want the first's sign-in", stored)
	}

	if locale != "fr-FR Europe/Paris" {
		t.Errorf("the second session's page reads %q, want the pinned fr-FR and Europe/Paris", locale)
	}

	second.destroy(t, p)
}

// realSession is a browser session restored from a golden, destroyed at its test's end
// if nothing destroyed it before.
type realSession struct {
	name, session string
	destroyed     bool
}

// restoreRealSession restores a browser session from the golden within ctx, settling it
// at the test's end unless the test settled it first.
func restoreRealSession(ctx context.Context, t *testing.T, p *Provider, env realHost, snapshot string,
	evidence provider.SnapshotEvidence,
) *realSession {
	t.Helper()

	s := &realSession{name: provider.InstanceName(freshLease(t)), session: freshLease(t)}

	t.Cleanup(func() {
		if s.destroyed {
			return
		}

		ctx, cancel := teardownContext(t)
		defer cancel()

		if err := settleRealSession(ctx, p, s.name); err != nil {
			t.Errorf("cleanup the session %s: %v", s.name, err)
		}
	})

	began := time.Now()

	if _, err := p.LaunchBrowser(ctx, provider.Spec{
		Name: s.name, Image: env.image, VCPU: 2, Memory: 4 * config.GiB, Trust: provider.TrustTrusted,
		Egress: egress.Observe(), Workload: provider.WorkloadBrowser,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: s.session},
		Browser:   &provider.BrowserSpec{SessionID: s.session},
	}, snapshot, evidence); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	t.Logf("session %s restored and released in %s", s.name, time.Since(began).Round(time.Millisecond))

	return s
}

// destroy settles the session, and stops the test when it cannot prove it settled: the
// session's cleanup then tries again, and nothing after runs beside what it left.
func (s *realSession) destroy(t *testing.T, p *Provider) {
	t.Helper()

	ctx, cancel := teardownContext(t)
	defer cancel()

	if err := settleRealSession(ctx, p, s.name); err != nil {
		t.Fatal(err)
	}

	s.destroyed = true
}

// settleRealSession destroys instance and proves it settled: stopped, found gone, and
// none of the host's rules naming it. A session's egress chains and map entries are keyed
// by its name, and a detach that failed keeps them for later, which a test that ends would
// leave to whatever takes the name next, so its detach is asked again while they stand.
func settleRealSession(ctx context.Context, p *Provider, instance string) error {
	teardown, err := p.Destroy(ctx, instance)
	if err != nil || teardown != provider.TeardownStopped {
		return fmt.Errorf("destroy %s = %v, %w, want it stopped", instance, teardown, err)
	}

	if _, found, err := p.Find(ctx, instance); err != nil || found {
		return fmt.Errorf("the destroyed session %s is found %t (%w)", instance, found, err)
	}

	// NO WORKSPACE LINK STAYS: the host was empty of them before the test, so one now is
	// the session's, which its destroy kept for an owner it could not prove.
	link, left, err := leftWorkspaceLink()

	switch {
	case err != nil:
		return err
	case left:
		return fmt.Errorf("the destroyed session %s left a workspace link %q on the host", instance, link)
	}

	for detaches := 0; ; detaches++ {
		named, err := rulesName(ctx, instance)

		switch {
		case err != nil:
			return err
		case !named:
			return nil
		case detaches == 3 || p.egress == nil:
			return fmt.Errorf("the host's rules still name %s once it was destroyed, after %d detaches", instance,
				detaches)
		}

		p.egress.Detach(ctx, instance)
	}
}

// realPage is a page of https://example.com/ in a session's browser, over its CDP.
type realPage struct {
	conn    net.Conn
	cdp     *cdpClient
	session string
}

// page opens https://example.com/ in the session's browser and waits for it to load.
func (s *realSession) page(t *testing.T, p *Provider) *realPage {
	t.Helper()

	stream, err := p.DialBrowser(t.Context(), s.name, s.session, guestbrowser.CDPPort)
	if err != nil {
		t.Fatalf("DialBrowser CDP: %v", err)
	}

	t.Cleanup(func() { _ = stream.Close() })

	conn, ok := stream.(net.Conn)
	if !ok {
		t.Fatal("the guest's stream is no net.Conn")
	}

	if err := conn.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	pg := &realPage{conn: conn, cdp: dialCDP(t, conn)}

	var target struct {
		TargetID string `json:"targetId"`
	}

	pg.cdp.call(t, "", "Target.createTarget", map[string]any{"url": "https://example.com/"}, &target)

	var attached struct {
		SessionID string `json:"sessionId"`
	}

	pg.cdp.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true},
		&attached)
	pg.session = attached.SessionID

	for deadline := time.Now().Add(time.Minute); ; time.Sleep(250 * time.Millisecond) {
		if pg.eval(t, "document.readyState === 'complete' ? document.title : ''") != "" {
			return pg
		}

		if time.Now().After(deadline) {
			t.Fatal("https://example.com/ did not load within a minute")
		}
	}
}

// eval evaluates expression in the page and answers its string value.
func (pg *realPage) eval(t *testing.T, expression string) string {
	t.Helper()

	var evaluated struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	pg.cdp.call(t, pg.session, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true},
		&evaluated)

	return evaluated.Result.Value
}

func (pg *realPage) close() { _ = pg.conn.Close() }

// requireNoWorkspaces skips on a host with a workspace's veth: a browser session's restore
// makes the host's workspace rules again for the test's range alone.
func requireNoWorkspaces(t *testing.T) {
	t.Helper()

	if link, ok := workspaceLink(t); ok {
		t.Skipf("this host runs workspaces (%s): the test would make their host rules again", link)
	}
}

// A TEST PUTS BACK THE HOST'S WORKSPACE TABLES AS THEY STOOD, and removes only one it made:
// a table another session left is listed before the test and is the same listing after,
// whatever the test made of it, and one that was not there is gone again.
//
// It changes nftables, so it runs only as root, only when BILLET_TEST_NFT_NETNS=1 says it
// was started in a network namespace of its own (unshare -n), and never in the namespace
// the machine's first process runs in.
func TestAHostsWorkspaceTablesAreKeptAsTheyStood(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("BILLET_TEST_NFT_NETNS") != "1" {
		t.Skip("set BILLET_TEST_NFT_NETNS=1 and run as root under unshare -n to run this")
	}

	own, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}

	if first, err := os.Readlink("/proc/1/ns/net"); err != nil || first == own {
		t.Fatalf("this is the machine's own network namespace (%s, %v): run it under unshare -n", own, err)
	}

	tables := workspacenet.HostTables()
	stood, made := tables[0], tables[1]

	another := "table " + stood + " {\n\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n" +
		"\t\tip daddr 10.224.0.0/18 counter packets 5 bytes 300 drop\n\t}\n}\n"

	load := exec.Command("nft", "-f", "-") //nolint:noctx // a short command this test composes
	load.Stdin = strings.NewReader(another)

	if out, err := load.CombinedOutput(); err != nil {
		t.Fatalf("load another session's table: %v: %s", err, out)
	}

	family, name, _ := strings.Cut(stood, " ")

	before, err := exec.Command("nft", "-s", "list", "table", family, name).Output() //nolint:noctx // a short command this test composes
	if err != nil {
		t.Fatal(err)
	}

	madeFamily, madeName, _ := strings.Cut(made, " ")

	remade := false

	t.Run("a test that remakes them", func(t *testing.T) {
		keepWorkspaceTables(t)

		remake := exec.Command("nft", "-f", "-") //nolint:noctx // a short command this test composes
		remake.Stdin = strings.NewReader("flush table " + stood + "\ntable " + made + " {\n\tchain postrouting {\n" +
			"\t\ttype nat hook postrouting priority srcnat; policy accept;\n\t\tip saddr 10.222.64.0/18 masquerade\n\t}\n}\n")

		if out, err := remake.CombinedOutput(); err != nil {
			t.Fatalf("remake the tables: %v: %s", err, out)
		}

		// THE CHANGE IS MADE, so what the parent reads after is the cleanup's work.
		if out, err := exec.Command("nft", "list", "table", madeFamily, madeName).Output(); err != nil { //nolint:noctx // a short command this test composes
			t.Fatalf("the remade table is not there: %v: %s", err, out)
		}

		remade = true
	})

	if !remade {
		t.Fatal("the test that remakes the tables did not run to its end, so its cleanup was not exercised")
	}

	after, err := exec.Command("nft", "-s", "list", "table", family, name).Output() //nolint:noctx // a short command this test composes
	if err != nil || !bytes.Equal(after, before) {
		t.Errorf("another session's table is not as it stood (%v):\n%s\nwant:\n%s", err, after, before)
	}

	// ITS COUNTERS AS THEY STOOD, which a listing without them would not show lost.
	counted, err := exec.Command("nft", "list", "table", family, name).Output() //nolint:noctx // a short command this test composes
	if err != nil || !strings.Contains(string(counted), "counter packets 5 bytes 300") {
		t.Errorf("another session's counter was not kept (%v):\n%s", err, counted)
	}

	// THE TABLE THE TEST MADE IS GONE, read from the inventory.
	inventory, err := exec.Command("nft", "list", "tables").Output() //nolint:noctx // a short command this test composes
	if err != nil {
		t.Fatalf("list the tables: %v", err)
	}

	if slices.Contains(strings.Split(string(inventory), "\n"), "table "+madeFamily+" "+madeName) {
		t.Errorf("the table the test made is still there:\n%s", inventory)
	}
}

// rulesName says whether any of the host's rules names instance.
func rulesName(ctx context.Context, instance string) (bool, error) {
	ruleset, err := exec.CommandContext(ctx, "nft", "-s", "list", "ruleset").Output()
	if err != nil {
		return false, fmt.Errorf("list the host's rules: %w", err)
	}

	return strings.Contains(string(ruleset), instance), nil
}

// leftWorkspaceLink is a workspace veth, or one pending, in this network namespace.
func leftWorkspaceLink() (string, bool, error) {
	links, err := net.Interfaces()
	if err != nil {
		return "", false, fmt.Errorf("list this namespace's links: %w", err)
	}

	for _, l := range links {
		if strings.HasPrefix(l.Name, workspacenet.LinkPrefix) || strings.HasPrefix(l.Name, workspacenet.PendingPrefix) {
			return l.Name, true, nil
		}
	}

	return "", false, nil
}
