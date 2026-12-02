package firecracker

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// servedTunnel records each listener it is handed, and closes it: a tunnel's Serve owns
// what it is given. The backend serves it on a goroutine of its own, so a test waits for
// the serve it expects (waitServed) before counting.
type servedTunnel struct {
	mu     sync.Mutex
	served []net.Addr
	each   chan struct{}
}

func newServedTunnel() *servedTunnel { return &servedTunnel{each: make(chan struct{}, 16)} }

func (s *servedTunnel) Serve(_ context.Context, ln net.Listener) error {
	s.mu.Lock()
	s.served = append(s.served, ln.Addr())
	s.mu.Unlock()

	s.each <- struct{}{}

	return ln.Close()
}

// waitServed waits for one more serve, failing the test if none comes.
func (s *servedTunnel) waitServed(t *testing.T) {
	t.Helper()

	select {
	case <-s.each:
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel was never served")
	}
}

// count is how many listeners it was served so far. A serve not made yet is not counted,
// so a test that a second listener was never made counts the namespace's listens, which
// the backend makes before it returns.
func (s *servedTunnel) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.served)
}

func anNFSHome() agentauth.GuestHome {
	return agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{Port: agentauth.NFSPort,
		FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}}
}

// anNFSHomeSpec is a checkout's spec carrying an nfs home and its tunnel, its egress
// reaching no storage network.
func anNFSHomeSpec(t *testing.T, tunnel provider.HomeTunnel) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	home := anNFSHome()
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Home: &home, HomeTunnel: tunnel}

	return spec
}

// AN NFS HOME IS SERVED ON THE GUEST'S GATEWAY AND PUSHED NAMING IT (#1178): its tunnel is
// handed a listener the workspace's namespace made on the guest's tap and gateway, the
// receiver is handed the home with that gateway as its server and no credential, the
// network record says the namespace admits it, and a launch asked again serves the same
// tunnel no second listener.
func TestAnNFSHomeIsServedOnTheGuestsGateway(t *testing.T) {
	t.Parallel()

	h, _, _, ns := checkoutHarnessOn(t)
	r, launch := receiverOn(t, h)
	tunnel := newServedTunnel()

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	tunnel.waitServed(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	gateway := netip.MustParsePrefix(res.Workspace.Gateway).Addr()

	ns.mu.Lock()
	listens := append([]fakeHomeListen(nil), ns.homes...)
	ns.mu.Unlock()

	if len(listens) != 1 || listens[0].device != res.Tap || listens[0].gateway != gateway {
		t.Fatalf("the namespace listened for homes %+v, want once on %s at %s", listens, res.Tap, gateway)
	}

	if tunnel.count() != 1 {
		t.Errorf("the tunnel was served %d listeners, want the one", tunnel.count())
	}

	r.mu.Lock()
	homes := r.homes
	r.mu.Unlock()

	if len(homes) != 1 {
		t.Fatalf("the receiver was handed %d homes", len(homes))
	}

	got, err := agentauth.ParseGuestHome(homes[0])
	if err != nil || got.Kind != agentauth.HomeKindNFS || got.NFS == nil || got.NFS.Server != gateway ||
		got.NFS.AccessPoint != anNFSHome().NFS.AccessPoint {
		t.Errorf("the receiver was handed %v, %v, want the nfs home on %s", got, err, gateway)
	}

	if !res.Workspace.Home {
		t.Error("the network record does not say its namespace admits the guest's home")
	}

	if n, err := res.Workspace.parse(); err != nil || !n.bindingFor(res.Tap).Home {
		t.Errorf("the namespace's binding admits no home: %v", err)
	}

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	ns.mu.Lock()
	again := len(ns.homes)
	ns.mu.Unlock()

	if again != 1 || tunnel.count() != 1 {
		t.Errorf("a launch asked again listened %d times and served %d, want the tunnel served once", again,
			tunnel.count())
	}
}

// A RUNNING WORKSPACE'S NFS HOME IS SERVED AGAIN WITH A NEW TUNNEL, AND NONE IS SERVED
// TO A FORK THAT WAS NEVER RECORDED MOUNTING ONE, OR NOT FOR THE NAMED WORKSPACE.
func TestARunningWorkspacesNFSHomeIsServedByItsNewTunnel(t *testing.T) {
	t.Parallel()

	h, _, _, ns := checkoutHarnessOn(t)
	_, launch := receiverOn(t, h)

	first := newServedTunnel()

	if _, err := launch(anNFSHomeSpec(t, first)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	first.waitServed(t)

	renewed := newServedTunnel()

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, renewed); err != nil {
		t.Fatalf("ServeWorkspaceHome: %v", err)
	}

	renewed.waitServed(t)

	if renewed.count() != 1 {
		t.Errorf("the new tunnel was served %d listeners", renewed.count())
	}

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, renewed); err != nil ||
		renewed.count() != 1 {
		t.Errorf("serving the same tunnel again answered %v and served it %d listeners", err, renewed.count())
	}

	other := newServedTunnel()

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, strings.Repeat("e", 32), other); err == nil ||
		!strings.Contains(err.Error(), "not recorded as workspace") || other.count() != 0 {
		t.Errorf("serving another workspace's home answered %v and served %d", err, other.count())
	}

	ns.mu.Lock()
	listens := len(ns.homes)
	ns.mu.Unlock()

	if listens != 2 {
		t.Errorf("the namespace listened %d times, want once per tunnel", listens)
	}
}

// A FORK WHOSE GUEST WAS RECORDED MOUNTING A CEPHFS HOME IS SERVED NO NFS HOME.
func TestACephFSHomesForkIsServedNoNFSHome(t *testing.T) {
	t.Parallel()

	h, _, launch := homeHarness(t)

	if _, err := launch(aHomeSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	tunnel := newServedTunnel()

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, tunnel); err == nil ||
		!strings.Contains(err.Error(), "never recorded to mount an nfs home") || tunnel.count() != 0 {
		t.Errorf("a cephfs home's fork answered %v and served %d", err, tunnel.count())
	}
}

// A LAUNCH'S NFS HOME IS WHOLE OR REFUSED BEFORE ANYTHING IS RESTORED: carried by a
// tunnel, with no storage network; and a tunnel carries nothing but an nfs home.
func TestAnNFSHomesLaunchIsCheckedWhole(t *testing.T) {
	t.Parallel()

	noTunnel := anNFSHomeSpec(t, nil)

	withStorage := anNFSHomeSpec(t, newServedTunnel())

	egress, err := withStorage.Egress.WithStorage([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	withStorage.Egress = egress

	cephWithTunnel := aHomeSpec(t)
	cephWithTunnel.Workspace.Deliveries.HomeTunnel = newServedTunnel()

	noHomeWithTunnel := aCheckoutSpec(t)
	noHomeWithTunnel.Workspace.Deliveries.HomeTunnel = newServedTunnel()

	for name, spec := range map[string]provider.Spec{
		"an nfs home with no tunnel":         noTunnel,
		"an nfs home with a storage network": withStorage,
		"a cephfs home with a tunnel":        cephWithTunnel,
		"a tunnel with no home":              noHomeWithTunnel,
	} {
		if err := checkWorkspaceLaunch(spec); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	if err := checkWorkspaceLaunch(anNFSHomeSpec(t, newServedTunnel())); err != nil {
		t.Errorf("a whole nfs home was refused: %v", err)
	}
}

// AN NFS HOME'S IDENTITY AS A JAIL RECORDS IT IS WHAT IT REACHES, never the gateway it is
// served on: the record written before the server is filled is the home pushed after.
func TestAnNFSHomesIdentityIsWhatItReaches(t *testing.T) {
	t.Parallel()

	home := anNFSHome()
	served := anNFSHome()
	served.NFS.Server = netip.MustParseAddr("172.16.0.1")

	if mountedHomeOf(home) != mountedHomeOf(served) {
		t.Errorf("the home's identity changed when its server was filled: %q, %q", mountedHomeOf(home),
			mountedHomeOf(served))
	}

	for name, change := range map[string]func(*agentauth.NFSHome){
		"another access point": func(h *agentauth.NFSHome) { h.AccessPoint = "fsap-00000000000000000" },
		"another file system":  func(h *agentauth.NFSHome) { h.FileSystem = "fs-00000000000000000" },
		"another uid":          func(h *agentauth.NFSHome) { h.UID++ },
	} {
		other := anNFSHome()
		change(other.NFS)

		if mountedHomeOf(other) == mountedHomeOf(home) {
			t.Errorf("a home reaching %s has the same identity", name)
		}
	}

	if strings.HasPrefix(mountedHomeOf(aHome()), agentauth.HomeKindNFS+" ") {
		t.Error("a cephfs home's identity reads as an nfs one's")
	}
}

// THE NAMESPACE ADMITS AN NFS HOME ONLY ONCE THE FORK IS RELEASED, as its binding says.
func TestANamespaceAdmitsItsHomeOnlyOnceReleased(t *testing.T) {
	t.Parallel()

	b := workspacenet.Binding{Guest: "tap0", Gateway: netip.MustParsePrefix("172.16.0.1/30"),
		Resolver: netip.MustParseAddr("10.0.0.1"), Home: true}

	held := b
	held.Held = true

	released, err := workspacenet.NamespaceScript(b)
	if err != nil {
		t.Fatal(err)
	}

	heldScript, err := workspacenet.NamespaceScript(held)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(released, "dport 2049") || strings.Contains(heldScript, "dport 2049") {
		t.Errorf("a released namespace admits its home %v, and a held one %v",
			strings.Contains(released, "dport 2049"), strings.Contains(heldScript, "dport 2049"))
	}
}
