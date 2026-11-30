//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// TWO FORKS OF ONE GOLDEN, EACH IN A NETWORK NAMESPACE OF ITS OWN, THROUGH THE REAL
// JAILER (#510).
//
// A golden is captured from a guest serving HTTP on a preview port, with its network
// recorded from the bridge's DHCP, and restored twice at once as workspaces: each fork
// resumes holding the golden's MAC and address, which on one bridge would be the same
// guest twice, and each is reached here only through its own namespace. It proves what
// the issue is done on, with real guests: the relay (DialWorkspace) reaches a fork's
// preview port and nothing else, and another workspace, a peer routed to the workspace
// range through the host, and the host's own processes are each refused, the host's own
// rules counting the attempts. It then destroys both and finds no veth and no namespace
// left. Times are logged beside docs/reference/records/workspace-snapshots.md.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WORKSPACE_NETWORK, a
// range for the forks' veths that overlaps nothing on the host. It shares the host's
// kernel with whatever node runs there: its egress host takes marks from the top of the
// range (WithFirstMark), its peer is a namespace and veth of its own, and it removes the
// workspace tables it made once no workspace veth is left.
func TestRealFirecrackerRestoresForksIntoNamespacesOfTheirOwn(t *testing.T) {
	env := requireRealHost(t)

	pool := os.Getenv("BILLET_TEST_WORKSPACE_NETWORK")
	if pool == "" {
		t.Skip("set BILLET_TEST_WORKSPACE_NETWORK to a range for the forks' veths to run this")
	}

	cfg := env.cfg
	cfg.WorkspaceNetwork = pool

	host := egress.NewHost(t.TempDir(), slog.Default(), egress.WithFirstMark(0xff00))
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a workspace's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	builder := provider.InstanceName(env.lease)
	snapshot := "selftest-ws-" + env.lease[:12]
	published := filepath.Join(p.snapshotsDir(), snapshot)

	// THE GOLDEN'S DISK GOES LAST, after the builder and every fork (cleanups run in
	// reverse), because each holds a mapping or a clone of it; the workspace tables go
	// after the forks too, once no veth is left.
	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})
	t.Cleanup(func() { removeWorkspaceTables(t) })
	t.Cleanup(func() {
		if _, err := p.Destroy(context.WithoutCancel(t.Context()), builder); err != nil {
			t.Errorf("cleanup the builder: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := os.RemoveAll(published); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	// A GUEST THAT SERVES HTTP ON THE PREVIEW PORT, started by the agent like any
	// command, still serving when it is captured and in every fork after.
	serve := []string{"/bin/bash", "-c", "cd /tmp && exec python3 -m http.server 8080 --bind 0.0.0.0"}

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Command: serve,
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration",
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	// LONG ENOUGH FOR THE AGENT TO HAVE STARTED THE SERVER, which nothing on the host can
	// ask a guest on the bridge (the host role's guard answers nothing a host sends a
	// guest there); a fork that is not serving fails the relay check below.
	time.Sleep(30 * time.Second)

	evidence, err := p.Capture(t.Context(), builder, snapshot, "workspace:selftest")
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	record := publishedRecord(t, published)
	if record.Network == nil {
		t.Fatal("the capture recorded no network, so no fork can be a workspace")
	}

	t.Logf("the golden's network: %+v", *record.Network)

	policy, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	names := []string{provider.InstanceName(freshLease(t)), provider.InstanceName(freshLease(t))}

	t.Cleanup(func() {
		for _, name := range names {
			if _, err := p.Destroy(context.WithoutCancel(t.Context()), name); err != nil {
				t.Errorf("cleanup the fork %s: %v", name, err)
			}
		}
	})

	errs := make([]error, len(names))
	took := make([]time.Duration, len(names))

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Add(1)

		go func() {
			defer wg.Done()

			began := time.Now()
			_, errs[i] = p.Restore(t.Context(), provider.Spec{
				Name: name, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Command: serve,
				Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration", Egress: policy,
				Workspace: &provider.WorkspaceSpec{PreviewPorts: []uint16{8080}},
			}, snapshot, evidence)
			took[i] = time.Since(began)
		}()
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("Restore of fork %d (%s): %v", i, names[i], err)
		}
	}

	t.Logf("restored 2 forks into namespaces of their own concurrently, each from request to running: %s, %s",
		took[0].Round(time.Millisecond), took[1].Round(time.Millisecond))

	links := make([]workspacenet.Link, len(names))

	for i, name := range names {
		res, err := resourcesOf(p.jailFor(name))
		if err != nil || res.Workspace == nil {
			t.Fatalf("the record of %s: %+v, %v", name, res.Workspace, err)
		}

		if res.Workspace.Address != record.Network.Address || res.Workspace.MAC != record.Network.MAC {
			t.Errorf("%s holds %s (%s), want the golden's %s (%s)", name, res.Workspace.Address, res.Workspace.MAC,
				record.Network.Address, record.Network.MAC)
		}

		if links[i], err = workspacenet.LinkFor(p.pool, mustTapIndex(t, res.Tap)); err != nil {
			t.Fatal(err)
		}
	}

	// THE RELAY REACHES EACH FORK'S PREVIEW PORT, the same address in each, through its
	// own namespace.
	for _, name := range names {
		began := time.Now()

		if status, err := previewGet(t, p, name); err != nil || status != http.StatusOK {
			t.Fatalf("GET / through %s's preview port: %d, %v", name, status, err)
		}

		t.Logf("the relay's first answer from %s took %s", name, time.Since(began).Round(time.Millisecond))
	}

	// AND NOTHING ELSE: not another port, by DialWorkspace or by a socket the namespace's
	// own rule refuses.
	if _, err := p.DialWorkspace(t.Context(), names[0], 22); !errors.Is(err, provider.ErrPortNotPermitted) {
		t.Errorf("DialWorkspace to port 22: %v", err)
	}

	a := p.workspaces.get(names[0])
	if a == nil {
		t.Fatal("no namespace is held for the first fork")
	}

	guest := netip.MustParseAddr(record.Network.Address)
	if err := dialFrom(t, a.ns, netip.AddrPortFrom(guest, 22)); err == nil {
		t.Error("a socket opened in the namespace reached the guest's port 22")
	}

	// NOTHING ELSE REACHES A FORK: another workspace, a peer on the physical network, the
	// host's own process, each counted by the host's own rules.
	target := netip.AddrPortFrom(links[0].NamespaceAddr.Addr(), 8080)

	if b := p.workspaces.get(names[1]); b == nil {
		t.Fatal("no namespace is held for the second fork")
	} else if err := dialFrom(t, b.ns, target); err == nil {
		t.Error("the other workspace's namespace reached the first fork's preview port")
	}

	peer := newWorkspacePeer(t, env.lease[:6], p.pool)
	forward, output := hostCounter(t, "forward"), hostCounter(t, "output")

	if err := dialIn(t, peer, target); err == nil {
		t.Error("a peer on the physical network reached the first fork's preview port")
	}

	if got := hostCounter(t, "forward"); got <= forward {
		t.Errorf("the host's forward rule counted %d, then %d: it did not refuse the peer", forward, got)
	}

	if err := dialIn(t, "", target); err == nil {
		t.Error("the host's own process reached the first fork's preview port")
	}

	if got := hostCounter(t, "output"); got <= output {
		t.Errorf("the host's output rule counted %d, then %d: it did not refuse the host's own process", output, got)
	}

	// A DESTROYED FORK LEAVES NO VETH, AND ITS NAMESPACE GOES WITH ITS VMM.
	for i, name := range names {
		if _, err := p.Destroy(t.Context(), name); err != nil {
			t.Fatalf("Destroy %s: %v", name, err)
		}

		if _, present, err := sysLinkAlias(links[i].Host); err != nil || present {
			t.Errorf("after Destroy, %s is present %v (%v)", links[i].Host, present, err)
		}
	}
}

// publishedRecord reads a published snapshot's compatibility record.
func publishedRecord(t *testing.T, published string) compatibility {
	t.Helper()

	dir, err := os.Open(published)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	record, _, err := readCompatibility(dir, filepath.Join(published, compatibilityFile))
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}

	return record
}

// previewGet is GET / on a fork's preview port, through the relay, retried for a few
// seconds while the restored guest settles.
func previewGet(t *testing.T, p *Provider, name string) (int, error) {
	t.Helper()

	deadline := time.Now().Add(15 * time.Second)

	for {
		status, err := previewGetOnce(t, p, name)
		if err == nil || time.Now().After(deadline) {
			return status, err
		}

		time.Sleep(250 * time.Millisecond)
	}
}

func previewGetOnce(t *testing.T, p *Provider, name string) (int, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, err := p.DialWorkspace(ctx, name, 8080)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // the read fails without it

	if _, err := fmt.Fprint(conn, "GET / HTTP/1.0\r\nHost: preview\r\n\r\n"); err != nil {
		return 0, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	return resp.StatusCode, nil
}

// newWorkspacePeer is a namespace on a veth of its own to the host, routed to the
// workspace range through it: a peer on the physical network, as far as the host can
// tell. Removed when the test ends.
func newWorkspacePeer(t *testing.T, tag string, pool netip.Prefix) string {
	t.Helper()

	ns, hostEnd := "wspeer-"+tag, "wsp"+tag

	remove := func() {
		_ = run("ip", "netns", "del", ns)     //nolint:errcheck // absent is the aim
		_ = run("ip", "link", "del", hostEnd) //nolint:errcheck // absent is the aim
	}

	remove()
	t.Cleanup(remove)

	sh(t, "ip", "netns", "add", ns)
	sh(t, "ip", "link", "add", hostEnd, "type", "veth", "peer", "name", "eth0", "netns", ns)
	sh(t, "ip", "addr", "add", "198.18.231.1/30", "dev", hostEnd)
	sh(t, "ip", "link", "set", hostEnd, "up")
	sh(t, "ip", "-n", ns, "addr", "add", "198.18.231.2/30", "dev", "eth0")
	sh(t, "ip", "-n", ns, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", ns, "route", "add", pool.String(), "via", "198.18.231.1")

	return ns
}

// removeWorkspaceTables removes the host's workspace tables, once no workspace veth is
// left that they guard.
func removeWorkspaceTables(t *testing.T) {
	t.Helper()

	entries, err := os.ReadDir(sysClassNet)
	if err != nil {
		t.Errorf("list the host's devices: %v", err)

		return
	}

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), workspacenet.LinkPrefix) {
			t.Logf("a workspace veth %s is still on the host, so its tables stay", e.Name())

			return
		}
	}

	for _, table := range workspacenet.HostTables() {
		family, name, _ := strings.Cut(table, " ")
		if err := run("nft", "delete", "table", family, name); err != nil {
			t.Logf("remove the table %s: %v", table, err)
		}
	}
}
