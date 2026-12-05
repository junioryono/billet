package firecracker

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// workspaceHost stands in for what a workspace changes on a host: the devices under the
// workspace veth names and the alias on each, the rules the host's tables and the
// namespace's table hold, and the order things happened in.
type workspaceHost struct {
	mu sync.Mutex
	// aliases is each device under a veth name and the alias the kernel keeps on it.
	aliases map[string]string
	// host and inside are what the host's tables and the namespace's hold.
	host, inside workspacenet.RuleCounts
	// insideScripts is every namespace ruleset applied, in order, and onInside is told
	// each as it is applied.
	insideScripts []string
	onInside      func(script string)
	// shortHost and shortInside name a chain ("family table chain") its rules leave
	// empty when they are applied, as a flush someone else ran would: listed with
	// nothing in it, absent from the listing.
	shortHost, shortInside string
	// shortHostLater is shortHost from the host rules' second application on, and
	// hostApplied how many there have been.
	shortHostLater string
	// hostScript is the last ruleset the host's rules were put in force with.
	hostScript  string
	hostApplied int
	// events is what happened, in order.
	events []string
	// netns is the --netns the jailer was given.
	netns string
	// aliasErr fails a read of an alias.
	aliasErr error
	// routes is what `ip -4 -j route show table all` lists; empty lists none.
	routes string
	// rules is what `ip -4 -j rule show` lists; empty lists a host's three defaults.
	rules string
	// peer is the name of the host's end of the veth last made, as it is now, and peerNS
	// the namespace (nsenter's arguments) its other end is in.
	peer, peerNS string
	// aliasSetErr fails setting an alias, and unmakeErr deleting a pair from inside its
	// namespace.
	aliasSetErr, unmakeErr error
	// aliasErrs fails a read of one device's alias.
	aliasErrs map[string]error
	// afterVeth sees the moment a veth is made, before anything else is asked.
	afterVeth func()
	// kernel is the egress host's fake nft, which holds what the lists did.
	kernel *egressKernel
}

func (w *workspaceHost) event(e string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.events = append(w.events, e)
}

func (w *workspaceHost) at(e string) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.at0(e)
}

// at0 is at for a caller holding w.mu.
func (w *workspaceHost) at0(e string) int { return slices.Index(w.events, e) }

func (w *workspaceHost) linkAlias(name string) (string, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.aliasErr != nil {
		return "", false, w.aliasErr
	}

	if err := w.aliasErrs[name]; err != nil {
		return "", false, err
	}

	alias, ok := w.aliases[name]

	return alias, ok, nil
}

// applied reads the ruleset a command was given and what its tables hold after it, with
// the chain emptied empty. The counts are the script's own (nft would hold what it was
// given), so what this proves is the provider's reading of the listing, the namespace's
// and the host's told apart, and a short one refused; the counts themselves are held
// to hand-written ones in workspacenet's tests and to the kernel's in the real ones.
func applied(t *testing.T, path, emptied string) workspacenet.RuleCounts {
	t.Helper()

	script, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("read the ruleset nft was given: %v", err)

		return nil
	}

	counts := workspacenet.ScriptRules(string(script))

	// EVERY CHAIN IT DECLARES IS HELD, with no rules as well as with some.
	for line := range strings.SplitSeq(string(script), "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[0] == "add" && f[1] == "chain" {
			counts[strings.Join(f[2:5], " ")] += 0
		}
	}

	// EMPTIED AS A FLUSH EMPTIES IT: the chain stays, its rules go.
	if emptied != "" {
		if _, ok := counts[emptied]; !ok {
			t.Errorf("the ruleset has no chain %s to empty", emptied)
		}

		counts[emptied] = 0
	}

	return counts
}

// listing is what nft lists of table, from what it holds.
func listing(counts workspacenet.RuleCounts, table string) []byte {
	var entries []string

	for chain, n := range counts {
		if !strings.HasPrefix(chain, table+" ") {
			continue
		}

		f := strings.Fields(chain)
		entries = append(entries, fmt.Sprintf(`{"chain":{"family":%q,"table":%q,"name":%q}}`, f[0], f[1], f[2]))

		for range n {
			entries = append(entries, fmt.Sprintf(`{"rule":{"family":%q,"table":%q,"chain":%q}}`, f[0], f[1], f[2]))
		}
	}

	return []byte(`{"nftables":[` + strings.Join(entries, ",") + `]}`)
}

// observe is the harness's refuse seam, used to see and change the fake host.
func (w *workspaceHost) observe(t *testing.T) func(bin string, args []string) error {
	t.Helper()

	return func(bin string, args []string) error {
		inside, netns := false, ""

		if bin == nsenterBinary {
			i := slices.Index(args, "--")
			if i < 0 || i+1 >= len(args) {
				return errors.New("nsenter without a command")
			}

			netns = strings.Join(args[:i], " ")
			bin, args, inside = args[i+1], args[i+2:], true
		}

		w.mu.Lock()
		defer w.mu.Unlock()

		switch {
		case strings.HasSuffix(bin, "jailer"):
			w.events = append(w.events, "jailer")

			if i := slices.Index(args, "--netns"); i >= 0 && i+1 < len(args) {
				w.netns = args[i+1]
			}
		case bin == ipBinary && inside && len(args) > 2 && args[0] == "link" && args[1] == "add":
			link := args[slices.Index(args, "name")+1]
			if _, taken := w.aliases[link]; taken {
				return errors.New("RTNETLINK answers: File exists")
			}

			w.aliases[link] = ""
			w.peer, w.peerNS = link, netns
			w.events = append(w.events, "veth")

			if w.afterVeth != nil {
				w.afterVeth()
			}
		case bin == ipBinary && inside && slices.Equal(args, []string{"link", "del", "dev", workspacenet.Uplink}):
			// THE NAMESPACE'S END TAKES THE HOST'S WITH IT, whatever that is named by now,
			// and only in the namespace that holds it.
			if netns != w.peerNS {
				return errors.New(`Cannot find device "veth0"`)
			}

			if w.unmakeErr != nil {
				return w.unmakeErr
			}

			delete(w.aliases, w.peer)
			w.events = append(w.events, "unmake "+w.peer)
		case bin == ipBinary && inside && args[0] == "tuntap":
			w.events = append(w.events, "tap")
		case bin == ipBinary && !inside && len(args) == 6 && args[1] == "set" && args[4] == "alias":
			if w.aliasSetErr != nil {
				return w.aliasSetErr
			}

			w.aliases[args[3]] = args[5]
			w.events = append(w.events, "alias")
		case bin == ipBinary && !inside && len(args) == 6 && args[1] == "set" && args[4] == "name":
			// A RENAME ONTO A NAME SOMEBODY HOLDS IS REFUSED, as the kernel refuses it.
			if _, taken := w.aliases[args[5]]; taken {
				return errors.New("RTNETLINK answers: File exists")
			}

			w.aliases[args[5]] = w.aliases[args[3]]
			delete(w.aliases, args[3])

			if w.peer == args[3] {
				w.peer = args[5]
			}
			w.events = append(w.events, "rename "+args[5])
		case bin == ipBinary && !inside && len(args) == 4 && args[0] == "link" && args[1] == "del":
			delete(w.aliases, args[3])
			w.events = append(w.events, "del "+args[3])
		case bin == nftBinary && slices.Contains(args, "-f"):
			path := args[slices.Index(args, "-f")+1]
			if inside {
				w.inside = applied(t, path, w.shortInside)
				w.events = append(w.events, "namespace rules")

				if raw, err := os.ReadFile(path); err == nil {
					w.insideScripts = append(w.insideScripts, string(raw))

					if w.onInside != nil {
						w.onInside(string(raw))
					}
				}
			} else {
				short := w.shortHost
				if w.hostApplied > 0 && w.shortHostLater != "" {
					short = w.shortHostLater
				}

				w.host = applied(t, path, short)

				if raw, err := os.ReadFile(path); err == nil {
					w.hostScript = string(raw)
				}
				w.hostApplied++
				w.events = append(w.events, "host rules")
			}
		}

		return nil
	}
}

// answer is the harness's answer seam: nft's listings of what the fake tables hold.
func (w *workspaceHost) answer(bin string, args []string) []byte {
	inside := bin == nsenterBinary
	if inside {
		i := slices.Index(args, "--")
		bin, args = args[i+1], args[i+2:]
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if bin == ipBinary && slices.Equal(args, []string{"-4", "-j", "route", "show", "table", "all"}) {
		if w.routes == "" {
			return []byte(`[]`)
		}

		return []byte(w.routes)
	}

	if bin == ipBinary && slices.Equal(args, []string{"-4", "-j", "rule", "show"}) {
		if w.rules == "" {
			return []byte(defaultRules)
		}

		return []byte(w.rules)
	}

	if bin != nftBinary || len(args) != 5 || args[1] != "list" {
		return nil
	}

	if inside {
		return listing(w.inside, args[3]+" "+args[4])
	}

	return listing(w.host, args[3]+" "+args[4])
}

// fakeNS is a workspace's namespace on a host with none: what was asked of it.
type fakeNS struct {
	mu       sync.Mutex
	path     string
	closed   bool
	listened []string
	dialed   []netip.AddrPort
	conns    []*idleConn
	// onClose sees the namespace let go, which is where a test records when, and onDial
	// sees a connection made, before it is answered.
	onClose func()
	onDial  func()
	// id is the namespace's identity, apart from its path as a real one's is: two
	// handles on one namespace have different paths. Zero gives one of its own.
	id uint64
	// idErr fails a read of its identity, and listenErr a DHCP listener in it.
	idErr     error
	listenErr error
	// homes are the listeners ListenHome made, each on loopback, by the device and gateway
	// it was asked for.
	homes []fakeHomeListen
}

// fakeHomeListen is one listener a fake namespace made for an nfs home.
type fakeHomeListen struct {
	device  string
	gateway netip.Addr
	ln      net.Listener
}

func (n *fakeNS) Path() string { return n.path }

// ListenHome listens on loopback for the home, recording the device and gateway it was
// asked for: the namespace it would be made in is the fake's.
func (n *fakeNS) ListenHome(ctx context.Context, device string, gateway netip.Addr) (net.Listener, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.listenErr != nil {
		return nil, n.listenErr
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	n.homes = append(n.homes, fakeHomeListen{device: device, gateway: gateway, ln: ln})

	return ln, nil
}

// Inode is the namespace's identity: id, or one of its own derived from its path.
func (n *fakeNS) Inode() (uint64, error) {
	if n.idErr != nil {
		return 0, n.idErr
	}

	if n.id != 0 {
		return n.id, nil
	}

	h := fnv.New64a()
	_, _ = h.Write([]byte(n.path))

	return h.Sum64(), nil
}

func (n *fakeNS) Dial(_ context.Context, to netip.AddrPort) (net.Conn, error) {
	n.mu.Lock()
	hook := n.onDial
	n.mu.Unlock()

	if hook != nil {
		hook()
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	n.dialed = append(n.dialed, to)

	// THE FAR END IS NO GUEST.
	a, b := net.Pipe()
	_ = b.Close()

	return a, nil
}

func (n *fakeNS) ListenDHCP(_ context.Context, device string) (net.PacketConn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.listenErr != nil {
		return nil, n.listenErr
	}

	n.listened = append(n.listened, device)
	c := &idleConn{closed: make(chan struct{})}
	n.conns = append(n.conns, c)

	return c, nil
}

func (n *fakeNS) Close() error {
	n.mu.Lock()
	onClose := n.onClose
	n.closed = true
	n.mu.Unlock()

	if onClose != nil {
		onClose()
	}

	return nil
}

func (n *fakeNS) state() (bool, []string, []netip.AddrPort, []*idleConn) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.closed, slices.Clone(n.listened), slices.Clone(n.dialed), slices.Clone(n.conns)
}

// idleConn is a DHCP socket no guest ever sends to: it waits until it is closed.
type idleConn struct {
	once   sync.Once
	closed chan struct{}
}

func (c *idleConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closed

	return 0, nil, net.ErrClosed
}

func (c *idleConn) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }

func (c *idleConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return nil
}

func (c *idleConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *idleConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *idleConn) SetDeadline(time.Time) error      { return nil }
func (c *idleConn) SetReadDeadline(time.Time) error  { return nil }
func (c *idleConn) SetWriteDeadline(time.Time) error { return nil }

// theGoldenNetwork is what a captured guest's network was.
func theGoldenNetwork() *goldenNetwork {
	return &goldenNetwork{
		Address: "172.31.0.57", MAC: "02:00:00:00:00:07", Gateway: "172.31.0.1/24",
		GatewayMAC: "5a:91:3c:00:00:01",
	}
}

// workspaceHarness is a harness ready to restore a workspace: a prepared egress host on
// a fake kernel, a workspace range whose first /30 is on loopback (so the list's resolver
// really binds), a fake host for the veth and the rules, and one namespace to make.
func workspaceHarness(t *testing.T, opts ...egress.Option) (*harness, *workspaceHost, *fakeNS) {
	t.Helper()

	k := &egressKernel{}
	h, _ := egressHarness(t, k, opts...)

	w := &workspaceHost{aliases: map[string]string{}, kernel: k}
	ns := &fakeNS{path: "/proc/4242/fd/9"}

	k.onScript = func(script string) {
		if strings.Contains(script, "add chain inet billet_egress_routed job_"+theInstance) {
			w.event("egress")
		}
	}

	h.p.pool = netip.MustParsePrefix("127.0.0.0/18")
	h.p.createNS = func() (netNamespace, error) { return ns, nil }
	h.p.openHostNS = func() (netNamespace, error) { return &fakeNS{path: "/proc/4242/fd/3", id: hostNamespaceID}, nil }
	h.p.linkAlias = w.linkAlias
	h.p.bridgeAddress = func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }

	h.mu.Lock()
	h.refuse = w.observe(t)
	h.answer = w.answer
	h.mu.Unlock()

	// WHAT A TEST LEFT SERVED IS LET GO, or its DHCP goroutine outlives the test: it runs
	// without the test's cancellation, as a guest's DHCP outlives the launch.
	t.Cleanup(func() { h.p.workspaces.drop(theInstance) })

	return h, w, ns
}

// publishWorkspaceGolden publishes a golden whose capture recorded its network, and
// answers its evidence.
func publishWorkspaceGolden(t *testing.T, h *harness) provider.SnapshotEvidence {
	t.Helper()

	dir := publish(t, h, "gold-1", 0o444)

	return writeCompatibility(t, h, dir, func(c *compatibility) { c.Network = theGoldenNetwork() })
}

// aWorkspaceSpec is a workspace restore that should succeed.
func aWorkspaceSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aRestoreSpec()
	spec.Egress = aList(t)
	spec.Workload, spec.JITConfig = provider.WorkloadWorkspace, ""
	spec.Workspace = &provider.WorkspaceSpec{
		WorkspaceID: theWorkspaceID, PreviewPorts: []uint16{8080}, Repository: "acme/widgets",
	}

	return spec
}

// restoreWorkspace restores spec from gold-1 against a fake VMM.
func restoreWorkspace(t *testing.T, h *harness, spec provider.Spec, want provider.SnapshotEvidence,
	whileJailed ...func(),
) (*fakeVMM, error) {
	t.Helper()

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) {
		// WHAT A TEST ASKS WHILE THE JAILER RUNS, before the restore has a guest running.
		for _, f := range whileJailed {
			f()
		}

		vmm = h.serveVMM(t, id)
	}
	h.mu.Unlock()

	_, err := h.p.Restore(t.Context(), spec, "gold-1", want)

	return vmm, err
}

// A WORKSPACE'S NETWORK IS MADE IN THE ORDER THAT LEAVES NO MOMENT OPEN: the host's rules
// proved first, the veth with this microVM's alias, the guest's list on the host's end
// before its tap exists, the namespace's rules proved before the VMM starts, and the VMM
// started in the namespace and pointed at its tap, which is on no bridge.
func TestAWorkspaceIsMadeInTheOrderThatLeavesNothingOpen(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	// THE RECORD IS ON DISK BEFORE THE NAMESPACE EXISTS, so a teardown after a crash at
	// any later step knows the veth there may be to find.
	var recordedFirst bool

	h.p.createNS = func() (netNamespace, error) {
		res, err := resourcesOf(h.p.jailFor(theInstance))
		recordedFirst = err == nil && res.Workspace != nil && res.Workspace.Link == "bw-0"

		return ns, nil
	}

	vmm, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if !recordedFirst {
		t.Error("the namespace was made before the workspace's network was recorded")
	}

	// THE VETH UNDER ITS PENDING NAME, ITS ALIAS, AND ONLY THEN THE VETH'S NAME.
	order := []string{"host rules", "veth", "alias", "rename bw-0", "egress", "tap", "namespace rules", "jailer"}
	for i := 1; i < len(order); i++ {
		if before, after := w.at(order[i-1]), w.at(order[i]); before < 0 || after < 0 || before > after {
			t.Fatalf("%q (%d) is not before %q (%d): %q", order[i-1], before, order[i], after, w.events)
		}
	}

	// AND THE HOST'S RULES ONCE MORE, after the namespace's and before the jailer, so a
	// flush since they were first proved does not start the guest without them.
	w.mu.Lock()
	again := slices.Index(w.events[w.at0("namespace rules"):], "host rules")
	w.mu.Unlock()

	if again < 0 || w.at("namespace rules")+again > w.at("jailer") {
		t.Errorf("the host's rules were not put in force again between the namespace's and the jailer: %q", w.events)
	}

	if w.netns != ns.path {
		t.Errorf("the jailer joined %q, want the workspace's namespace %q", w.netns, ns.path)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if res.Workspace == nil || res.Workspace.Link != "bw-0" || res.Workspace.HostAddr != "127.0.0.1/30" ||
		res.Workspace.Address != "172.31.0.57" || !slices.Equal(res.Workspace.PreviewPorts, []uint16{8080}) {
		t.Fatalf("the workspace was recorded as %+v", res.Workspace)
	}

	if alias := w.aliases["bw-0"]; alias != workspacenet.LinkAlias(theInstance) {
		t.Errorf("the host's end carries the alias %q, want %q", alias, workspacenet.LinkAlias(theInstance))
	}

	// THE TAP IS IN THE NAMESPACE, CARRYING THE GOLDEN'S GATEWAY, AND ON NO BRIDGE.
	for _, run := range h.commands() {
		line := run.bin + " " + strings.Join(run.args, " ")
		if run.bin == ipBinary && (slices.Contains(run.args, "tuntap") || slices.Contains(run.args, "master")) {
			t.Errorf("a tap was made or bridged in the host's namespace: %s", line)
		}
	}

	for _, want := range []string{
		// THE HOST'S END TO THE HOST'S NAMESPACE BY ITS HANDLE, never by a pid.
		"nsenter --net=" + ns.path + " -- ip link add veth0 type veth peer name bwp-0 netns /proc/4242/fd/3",
		"ip link set dev bwp-0 alias " + workspacenet.LinkAlias(theInstance),
		"ip link set dev bwp-0 name bw-0",
		"nsenter --net=" + ns.path + " -- ip link set dev " + res.Tap + " address 5a:91:3c:00:00:01",
		"nsenter --net=" + ns.path + " -- ip addr add 172.31.0.1/24 dev " + res.Tap,
		"ip addr add 127.0.0.1/30 dev bw-0",
	} {
		if !strings.Contains(h.everyArgument(), want) {
			t.Errorf("no command ran %q:\n%s", want, h.everyArgument())
		}
	}

	load, _ := vmm.bodyPut("/snapshot/load")
	overrides := field[[]any](t, load, "network_overrides")

	if len(overrides) != 1 {
		t.Errorf("the restore overrides %v, want one interface", overrides)
	} else if override, ok := overrides[0].(map[string]any); !ok || override["host_dev_name"] != res.Tap {
		t.Errorf("the restore points the guest at %v, want its own tap %s", overrides, res.Tap)
	}

	// SERVED THE GUEST'S DHCP ON ITS TAP, and still holding the namespace.
	closed, listened, _, _ := ns.state()
	if closed || !slices.Equal(listened, []string{res.Tap}) {
		t.Errorf("the namespace is closed %v and served DHCP on %q, want it held and served on %s", closed,
			listened, res.Tap)
	}
}

// A WORKSPACE THIS NODE CANNOT RUN IS REFUSED BEFORE ANYTHING IS MADE: no clone, no
// namespace, no command at all.
func TestAWorkspaceThisNodeCannotRunIsRefusedBeforeAnythingIsMade(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*testing.T, *harness, *workspaceHost, *provider.Spec)
		says   string
	}{
		"a cold boot": {func(_ *testing.T, _ *harness, _ *workspaceHost, s *provider.Spec) { s.Disk = 0 },
			"never a cold boot"},
		"no list": {func(_ *testing.T, _ *harness, _ *workspaceHost, s *provider.Spec) { s.Egress = nil },
			"always a list"},
		"no range": {func(_ *testing.T, h *harness, _ *workspaceHost, _ *provider.Spec) {
			h.p.pool = netip.Prefix{}
		}, "workspace_network"},
		"a repeated preview port": {func(_ *testing.T, _ *harness, _ *workspaceHost, s *provider.Spec) {
			s.Workspace.PreviewPorts = []uint16{8080, 8080}
		}, "twice"},
		"host rules that will not hold": {func(_ *testing.T, _ *harness, w *workspaceHost, _ *provider.Spec) {
			w.shortHost = "inet billet_workspace forward"
		}, "not in force"},
		// UNTRUSTED ON A NODE THAT ACCEPTS UNTRUSTED WORK: refused by every restore's own
		// rule before the workspace's is reached, and before anything is made either way.
		"an untrusted spec": {func(_ *testing.T, h *harness, _ *workspaceHost, s *provider.Spec) {
			h.p.cfg.UntrustedBridge = "br1"
			s.Trust = provider.TrustUntrusted
		}, "untrusted work"},
		// A ROUTE AN OVERLAY HOLDS IN A TABLE OF ITS OWN, through a device with one address.
		"a route the range would shadow": {func(_ *testing.T, _ *harness, w *workspaceHost, _ *provider.Spec) {
			w.routes = `[{"dst":"default","dev":"eth0"},{"dst":"127.0.0.0/16","dev":"mesh0","table":"65743"}]`
		}, "shadow"},
		"routes that cannot be read": {func(_ *testing.T, _ *harness, w *workspaceHost, _ *provider.Spec) {
			w.routes = `not json`
		}, "could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, w, ns := workspaceHarness(t)
			want := publishWorkspaceGolden(t, h)
			spec := aWorkspaceSpec(t)
			tc.change(t, h, w, &spec)

			made := 0
			h.p.createNS = func() (netNamespace, error) {
				made++

				return ns, nil
			}

			var err error
			if name == "a cold boot" {
				_, err = h.p.Launch(t.Context(), spec)
			} else {
				_, err = restoreWorkspace(t, h, spec, want)
			}

			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("got %v, want a refusal saying %q", err, tc.says)
			}

			assertNothingClaimed(t, h)

			if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
				t.Errorf("a refused workspace cloned %v", cloned)
			}

			if made != 0 || w.at("veth") >= 0 || w.at("jailer") >= 0 {
				t.Errorf("a refused workspace made %d namespaces and %q", made, w.events)
			}
		})
	}

	// A GOLDEN WHOSE CAPTURE RECORDED NO NETWORK, which no workspace can resume.
	h, w, _ := workspaceHarness(t)
	dir := publish(t, h, "gold-1", 0o444)
	want := writeCompatibility(t, h, dir, func(*compatibility) {})

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); !errors.Is(err, errNotWorkspaceGolden) {
		t.Fatalf("a golden with no network restored as a workspace: %v", err)
	}

	if w.at("veth") >= 0 {
		t.Errorf("a refused workspace made something: %q", w.events)
	}

	assertNothingClaimed(t, h)
}

// assertNothingClaimed holds that no uid or device index was claimed: a refusal before
// anything is claimed costs the host nothing.
func assertNothingClaimed(t *testing.T, h *harness) {
	t.Helper()

	for _, kind := range []string{"uids", "taps"} {
		entries, err := os.ReadDir(h.p.claimsDir(kind))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		if len(entries) != 0 {
			t.Errorf("a refused workspace left %d %s claimed", len(entries), kind)
		}
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused workspace left its jail: %v", err)
	}
}

// A NAMESPACE WHOSE RULES ARE NOT PROVED IN FORCE REFUSES THE WORKSPACE: the VMM never
// starts, the namespace is let go, and the veth made for it is deleted on its alias.
func TestANamespaceWhoseRulesAreNotInForceRefusesTheWorkspace(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)
	w.shortInside = "inet billet_ws output"

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err == nil ||
		!strings.Contains(err.Error(), "put the namespace's rules in force") {
		t.Fatalf("Restore = %v, want it refused for the namespace's rules", err)
	}

	if w.at("jailer") >= 0 {
		t.Fatalf("the VMM started without its namespace's rules: %q", w.events)
	}

	if closed, _, _, _ := ns.state(); !closed {
		t.Error("the namespace of a refused workspace is still held")
	}

	if w.at("del bw-0") < 0 {
		t.Errorf("the veth of a refused workspace was not deleted: %q", w.events)
	}

	// AND ITS LIST COMES OFF, its guest proved never to have run.
	if !w.kernel.holds("delete chain inet billet_egress_routed job_" + theInstance) {
		t.Errorf("the list of a refused workspace was left on its veth's name: %q", w.kernel.all())
	}

	if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the tap index of a refused workspace is still claimed: %v", err)
	}
}

// A TEARDOWN DELETES A WORKSPACE'S VETH ONLY ON THE KERNEL'S ALIAS NAMING IT, lets the
// namespace and its DHCP go once the VMM is gone, and keeps the device index claimed
// while a device under its name is somebody else's or cannot be judged.
func TestATeardownDeletesAVethOnlyOnItsAlias(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if w.at("del bw-0") < 0 {
		t.Errorf("Destroy left the workspace's veth: %q", w.events)
	}

	closed, _, _, conns := ns.state()
	if !closed || len(conns) != 1 || !conns[0].isClosed() {
		t.Errorf("Destroy left the namespace held (%v) or its DHCP served", !closed)
	}

	for name, tc := range map[string]struct {
		alias string
		err   error
	}{
		"another microVM's": {alias: "billet:" + provider.InstanceName("0000"), err: nil},
		"no alias":          {alias: "", err: nil},
		"could not tell":    {err: errors.New("permission denied")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			w := &workspaceHost{aliases: map[string]string{"bw-3": tc.alias}, aliasErr: tc.err}
			h.p.linkAlias = w.linkAlias

			keep, err := h.p.removeWorkspaceLink(t.Context(), "bt-3", theInstance)
			if (tc.err != nil) != (err != nil) {
				t.Errorf("removeWorkspaceLink = %v", err)
			}

			if keep.Tap != "bt-3" {
				t.Errorf("the device index was released while bw-3 is not proved this microVM's")
			}

			if h.ranWith("del") {
				t.Errorf("a device not proved this microVM's was deleted:\n%s", h.everyArgument())
			}
		})
	}

	// NO DEVICE AT ALL IS NOTHING TO KEEP, and a guest that was never a workspace has none.
	h2 := newHarness(t)
	h2.p.linkAlias = (&workspaceHost{aliases: map[string]string{}}).linkAlias

	if keep, err := h2.p.removeWorkspaceLink(t.Context(), "bt-3", theInstance); err != nil || keep.Tap != "" {
		t.Errorf("with no device: keep %+v, %v", keep, err)
	}
}

// A WORKSPACE IS REACHED ONLY ON A PREVIEW PORT, from inside its namespace, at the
// golden's address; nothing that is not a workspace is reached at all.
func TestAWorkspaceIsReachedOnlyOnAPreviewPort(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if _, err := h.p.DialWorkspace(t.Context(), theInstance, 22); !errors.Is(err, provider.ErrPortNotPermitted) {
		t.Errorf("DialWorkspace to port 22 = %v, want it refused", err)
	}

	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace to the preview port: %v", err)
	}
	_ = conn.Close()

	if _, _, dialed, _ := ns.state(); !slices.Equal(dialed, []netip.AddrPort{netip.MustParseAddrPort("172.31.0.57:8080")}) {
		t.Errorf("dialed %v, want only the golden's address on the preview port", dialed)
	}

	plain := newHarness(t)
	plain.launch(t)

	if _, err := plain.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Errorf("DialWorkspace to a guest on a bridge = %v, want it refused as no workspace", err)
	}
}

// A PREVIEW REACHES ONLY A FORK RECORDED PROVED UNIQUE AND RELEASED (#938): until then
// what listens in it is its golden's, resumed.
func TestAPreviewReachesOnlyAForkProvedAndReleased(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*resources){
		"never recorded released": func(res *resources) { res.Released = false },
		"no proof":                func(res *resources) { res.Unique = nil },
		"an empty proof":          func(res *resources) { res.Unique = &uniqueRecord{} },
	} {
		h, _, ns := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
			t.Fatalf("Restore: %v", err)
		}

		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		if _, err := h.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
			t.Errorf("%s: DialWorkspace = %v, want it refused as not yet running", name, err)
		}

		if _, _, dialed, _ := ns.state(); len(dialed) != 0 {
			t.Errorf("%s: dialed %v, want nothing", name, dialed)
		}
	}
}

// A PREVIEW IS REFUSED WHEN THE FORK IT REACHED IS NOT THE ONE ITS RECORD PROVED: a VMM
// restored under the same name between the record's read and the connection writes a
// record with no proof until it proves itself, and the connection is closed.
func TestAPreviewReadsTheProofAgainOnceConnected(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	j := h.p.jailFor(theInstance)

	ns.mu.Lock()
	ns.onDial = func() {
		res, err := resourcesOf(j)
		if err != nil {
			t.Error(err)

			return
		}

		res.Released, res.Unique = false, nil
		if err := h.p.writeResources(j, res); err != nil {
			t.Error(err)
		}
	}
	ns.mu.Unlock()

	if _, err := h.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
		t.Errorf("a preview whose fork was restored again while it connected = %v, want it refused", err)
	}
}

// A WORKSPACE'S TERMINAL IS NOT DIALLED until its fork is recorded proved and released:
// DialGuest refuses before it reaches for the guest's vsock.
func TestAWorkspacesTerminalIsNotDialledBeforeItsProof(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Released = false
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.DialGuest(t.Context(), theInstance, 7022); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
		t.Errorf("DialGuest to an unreleased fork's terminal = %v, want it refused before any dial", err)
	}
}

// A WORKSPACE'S FORK IS REACHED AT ITS HOLD ALONE until it is recorded proved unique and
// released; a guest that is no workspace's is reached as it was.
func TestAWorkspacesForkIsReachedAtItsHoldAloneUntilProved(t *testing.T) {
	t.Parallel()

	proof := &uniqueRecord{MachineID: "0123456789abcdef", HostKeys: "1123456789abcdef",
		Hostname: "2123456789abcdef", Docker: "3123456789abcdef"}
	malformed := &uniqueRecord{MachineID: "not-a-digest", HostKeys: "1123456789abcdef",
		Hostname: "2123456789abcdef", Docker: "3123456789abcdef"}

	for _, c := range []struct {
		name  string
		res   resources
		port  int
		reach bool
	}{
		{"a job's guest", resources{}, 7022, true},
		{"an unproved fork at its hold", resources{Workspace: &workspaceRecord{}}, guesthold.Port, true},
		{"an unproved fork's terminal", resources{Workspace: &workspaceRecord{}}, 7022, false},
		{"a proved fork never released", resources{Workspace: &workspaceRecord{}, Unique: proof}, 7022, false},
		{"a released fork with a malformed proof", resources{Workspace: &workspaceRecord{}, Released: true,
			Unique: malformed}, 7022, false},
		{"a released fork missing a digest", resources{Workspace: &workspaceRecord{}, Released: true,
			Unique: &uniqueRecord{MachineID: proof.MachineID}}, 7022, false},
		{"a proved, released fork", resources{Workspace: &workspaceRecord{}, Released: true, Unique: proof}, 7022,
			true},
	} {
		err := reachable(c.res, c.port)
		if (err == nil) != c.reach || (err != nil && !errors.Is(err, provider.ErrWorkspaceNotRunning)) {
			t.Errorf("%s on port %d: reachable = %v, want reached %t", c.name, c.port, err, c.reach)
		}
	}
}

// wayOut reports whether a namespace ruleset lets the guest out of its namespace.
func wayOut(script string) bool {
	return strings.Contains(script, "forward iifname") && strings.Contains(script, "oifname \""+workspacenet.Uplink+"\" accept")
}

// A RESTORED FORK REACHES NOTHING BEYOND ITS NAMESPACE UNTIL IT IS RELEASED (#1070): its
// rules are put in force held before its VMM, and opened only once its release is
// recorded.
func TestAForkReachesNothingBeyondItsNamespaceUntilReleased(t *testing.T) {
	t.Parallel()

	h, host, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	var heldAtRelease bool

	// AT EVERY APPLY, AN OPEN RULESET ONLY OVER A RECORD THAT SAYS PROVED AND RELEASED, so
	// an open between the guest's release and its durable record is seen.
	spec := aWorkspaceSpec(t)

	var openedEarly atomic.Bool

	host.mu.Lock()
	host.onInside = func(script string) {
		if !wayOut(script) {
			return
		}

		if res, err := resourcesOf(h.p.jailFor(spec.Name)); err != nil || !res.Released || !res.Unique.proved() {
			openedEarly.Store(true)
		}
	}
	host.mu.Unlock()

	h.hold.mu.Lock()
	h.hold.beforeRelease = func(string) {
		host.mu.Lock()
		defer host.mu.Unlock()

		scripts := host.insideScripts
		heldAtRelease = len(scripts) > 0 && !wayOut(scripts[len(scripts)-1])
	}
	h.hold.mu.Unlock()

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	host.mu.Lock()
	scripts := slices.Clone(host.insideScripts)
	host.mu.Unlock()

	if openedEarly.Load() {
		t.Error("the fork's namespace was opened over a record that did not say it was proved and released")
	}

	if !heldAtRelease {
		t.Error("the fork's namespace let it out before its release")
	}

	if len(scripts) < 2 || wayOut(scripts[0]) || !wayOut(scripts[len(scripts)-1]) {
		t.Errorf("the namespace's rules were applied %d times, the first open %t, the last open %t; want held, "+
			"then open", len(scripts), len(scripts) > 0 && wayOut(scripts[0]),
			len(scripts) > 0 && wayOut(scripts[len(scripts)-1]))
	}
}

// A RECOVERY PUTS A WORKSPACE'S RULES IN FORCE AS ITS RECORD SAYS EVEN WHERE ITS DHCP
// CANNOT BE SERVED (#1070): a node that died between a fork's release and opening its
// namespace left it held, and its namespace is opened before anything else is tried.
func TestARecoveryOpensAReleasedForksNamespaceWhateverItsDHCP(t *testing.T) {
	t.Parallel()

	h, wsHost, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	j, res, n, err := h.p.workspaceJail(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	unreleased := res
	unreleased.Released = false

	if err := h.p.applyNamespaceRules(t.Context(), j, unreleased, n,
		[]string{"--net=" + h.p.workspaces.get(theInstance).ns.Path(), "--"}); err != nil {
		t.Fatalf("hold the released fork's namespace: %v", err)
	}

	h.p.workspaces.drop(theInstance)

	again := &fakeNS{path: "/proc/77/ns/net", listenErr: errors.New("address already in use")}
	h.p.openNS = func(int) (netNamespace, error) { return again, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	wsHost.mu.Lock()
	last := wsHost.insideScripts[len(wsHost.insideScripts)-1]
	wsHost.mu.Unlock()

	if !wayOut(last) {
		t.Error("a recovery whose DHCP failed left a released fork's namespace held")
	}
}

// AN EARLIER PROCESS'S WORKSPACE IS SERVED AGAIN, through its VMM's namespace opened
// between two proofs of the pid, and one already served is left alone.
func TestKeepWorkspacesServesAnEarlierProcesssWorkspace(t *testing.T) {
	t.Parallel()

	h, wsHost, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// THE PROCESS THAT STARTED IT IS GONE: nothing of its namespace is held here.
	h.p.workspaces.drop(theInstance)

	var opened []int

	again := &fakeNS{path: "/proc/77/ns/net"}
	h.p.openNS = func(pid int) (netNamespace, error) {
		opened = append(opened, pid)

		return again, nil
	}
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	running := []*provider.Instance{{Name: theInstance, Running: true}}
	h.p.KeepWorkspaces(t.Context(), running)

	_, listened, _, _ := again.state()
	if len(opened) != 1 || len(listened) != 1 {
		t.Fatalf("opened %v and served on %v, want the VMM's namespace opened once and served", opened, listened)
	}

	// ITS RULES PUT IN FORCE AS ITS RECORD SAYS: released, open.
	wsHost.mu.Lock()
	scripts := slices.Clone(wsHost.insideScripts)
	wsHost.mu.Unlock()

	if len(scripts) < 3 || !wayOut(scripts[len(scripts)-1]) {
		t.Errorf("a recovered released workspace's namespace is not open")
	}

	h.p.KeepWorkspaces(t.Context(), running)

	if len(opened) != 1 {
		t.Errorf("a workspace still served was opened again: %v", opened)
	}

	// AND IT IS DIALLED THROUGH THE NAMESPACE NOW HELD, marked ready, not by opening its
	// VMM's again for every dial.
	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace to a recovered workspace: %v", err)
	}

	_ = conn.Close()

	if _, _, dialed, _ := again.state(); len(dialed) != 1 || len(opened) != 1 {
		t.Errorf("a recovered workspace was dialled %v with its VMM's namespace opened %v times; want once, through "+
			"the namespace held", dialed, len(opened))
	}

	// A PID THAT CHANGED HANDS WHILE ITS NAMESPACE WAS OPENED IS NOT SERVED.
	h.p.workspaces.drop(theInstance)

	changed := &fakeNS{path: "/proc/78/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) { return changed, nil }

	calls := 0
	h.p.pidOwner = func(int, string) (bool, error) {
		calls++

		return calls == 1, nil
	}

	h.p.KeepWorkspaces(t.Context(), running)

	if h.p.workspaces.get(theInstance) != nil {
		t.Error("a namespace opened under a pid that changed hands was served")
	}

	// AND THE HANDLE OPENED FOR IT IS LET GO, or it holds whatever namespace that was.
	if closed, listened, _, _ := changed.state(); !closed || len(listened) != 0 {
		t.Errorf("the namespace opened under a pid that changed hands: closed %v, served on %v; want it let go "+
			"and never served", closed, listened)
	}

	// AND AN INSTANCE THAT IS NOT RUNNING IS NOT ASKED ABOUT AT ALL.
	idle := &fakeNS{path: "/proc/79/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) { return idle, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: false}})

	if _, listened, _, _ := idle.state(); len(listened) != 0 {
		t.Errorf("an instance that is not running was served on %v", listened)
	}
}

// A CAPTURE RECORDS THE GUEST'S NETWORK from the host's records, and one that cannot
// read it still publishes, as a golden no workspace can be restored from.
func TestACaptureRecordsTheGuestsNetwork(t *testing.T) {
	t.Parallel()

	for name, network := range map[string]*goldenNetwork{"read": theGoldenNetwork(), "unreadable": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.p.goldenNet = func(resources) (*goldenNetwork, error) {
				if network == nil {
					return nil, errors.New("no lease for that hardware address")
				}

				return network, nil
			}
			h.launchGolden(t)

			if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
				t.Fatalf("Capture: %v", err)
			}

			dir, err := os.Open(filepath.Join(h.p.snapshotsDir(), "gold-1"))
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()

			record, _, err := readCompatibility(dir, filepath.Join(dir.Name(), compatibilityFile))
			if err != nil {
				t.Fatalf("read the published record: %v", err)
			}

			if record.Format != compatibilityFormat || compatibilityFormat != 5 {
				t.Errorf("the record is format %d, want %d (5)", record.Format, compatibilityFormat)
			}

			if (network == nil) != (record.Network == nil) || (network != nil && *record.Network != *network) {
				t.Errorf("the record holds the network %+v, want %+v", record.Network, network)
			}
		})
	}
}

// A FORMAT 4 RECORD STILL READS, AS ONE WITH NO NETWORK, and one that names a network it
// cannot have is refused.
func TestAFormat4RecordReadsWithNoNetwork(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)

	writeCompatibility(t, h, dir, func(c *compatibility) { c.Format = 4 })

	if _, _, err := h.restoreWith(t, "gold-1"); err == nil {
		t.Fatal("the restore of a format 4 record, checked against a format 5 record's evidence, succeeded")
	}

	want := writeCompatibility(t, h, dir, func(c *compatibility) { c.Format = 4 })

	if _, _, err := h.restoreExpecting(t, "gold-1", want); err != nil {
		t.Fatalf("a format 4 record did not restore on the bridge: %v", err)
	}

	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	writeCompatibility(t, h, dir, func(c *compatibility) { c.Format, c.Network = 4, theGoldenNetwork() })

	if _, _, err := readCompatibility(f, filepath.Join(dir, compatibilityFile)); !errors.Is(err, errSnapshotIncompatible) {
		t.Errorf("a format 4 record naming a network read as %v", err)
	}
}

// EVERY TAP INDEX HAS A VETH: this package allocates tap indices below maxTaps, and a
// workspace's veth is named and addressed by its tap's index, up to config's count.
func TestEveryTapIndexHasAWorkspaceVeth(t *testing.T) {
	t.Parallel()

	if limits := []int{config.MaxWorkspaceLinks, maxTaps}; slices.Min(limits) != slices.Max(limits) {
		t.Errorf("veths and taps hold %v: a tap index past the veths has no network", limits)
	}
}

// A WORKSPACE RANGE OVERLAPPING AN ADDRESS THIS HOST HOLDS IS REFUSED, but not one its own
// veths hold, which are in it by design; could not tell refuses too.
func TestAWorkspaceRangeOverlappingTheHostIsRefused(t *testing.T) {
	t.Parallel()

	pool := netip.MustParsePrefix("10.77.0.0/18")
	held := func(devices map[string][]netip.Prefix, err error) func() (map[string][]netip.Prefix, error) {
		return func() (map[string][]netip.Prefix, error) { return devices, err }
	}

	// THE KERNEL'S ALIAS SAYS WHICH VETH IS BILLET'S: bw-3 is, bw-4 is somebody's, bw-5's
	// cannot be read, and bw-6 went since the addresses were read. Nothing else is asked,
	// a name no veth has (bw-vpn) least of all, which sysLinkAlias refuses: asking about
	// one cannot be told.
	alias := func(name string) (string, bool, error) {
		switch name {
		case "bw-3":
			return workspacenet.LinkAlias(theInstance), true, nil
		case "bw-4":
			return "somebody's own device", true, nil
		case "bw-6":
			return "", false, nil
		}

		return "", false, errors.New("permission denied")
	}

	for name, tc := range map[string]struct {
		pool    netip.Prefix
		devices map[string][]netip.Prefix
		err     error
		says    string
	}{
		"a bridge inside it": {pool, map[string][]netip.Prefix{"br0": {netip.MustParsePrefix("10.77.4.0/24")}}, nil,
			"overlaps"},
		"a route around it": {pool, map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("10.0.0.0/8")}}, nil,
			"overlaps"},
		"its own veth":   {pool, map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.77.0.12/30")}}, nil, ""},
		"elsewhere":      {pool, map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("192.0.2.0/24")}}, nil, ""},
		"could not tell": {pool, nil, errors.New("netlink: permission denied"), "could not tell whether node"},
		"an IPv6 address only": {pool, map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("fd00::/8")}}, nil,
			""},
		// A NAME WITH THE PREFIX IS NOT A VETH OF BILLET'S BY THAT ALONE, and the host's
		// rules would catch it: refused, wherever its address is.
		"a device named like one": {
			pool, map[string][]netip.Prefix{"bw-vpn": {netip.MustParsePrefix("192.0.2.1/24")}}, nil, "rename it",
		},
		"a device named like one, and no range": {
			netip.Prefix{}, map[string][]netip.Prefix{"bw-vpn": {netip.MustParsePrefix("10.77.8.1/24")}}, nil, "",
		},
		"somebody's bw-4 inside it": {
			pool, map[string][]netip.Prefix{"bw-4": {netip.MustParsePrefix("10.77.8.1/24")}}, nil, "rename it",
		},
		"somebody's bw-4 outside it": {
			pool, map[string][]netip.Prefix{"bw-4": {netip.MustParsePrefix("192.0.2.1/24")}}, nil, "rename it",
		},
		"somebody's bw-4, and no range": {
			netip.Prefix{}, map[string][]netip.Prefix{"bw-4": {netip.MustParsePrefix("10.77.8.1/24")}}, nil, "",
		},
		"a veth whose alias cannot be read": {
			pool, map[string][]netip.Prefix{"bw-5": {netip.MustParsePrefix("10.77.0.20/30")}}, nil, "could not tell",
		},
		"a veth gone since its address was read": {
			pool, map[string][]netip.Prefix{"bw-6": {netip.MustParsePrefix("10.200.0.24/30")}}, nil, "",
		},
		// A RANGE CHANGED OR REMOVED UNDER A RUNNING WORKSPACE.
		"its veth outside it": {
			pool, map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.200.0.12/30")}}, nil,
			"destroy its workspace",
		},
		"no range, and its veth here": {
			netip.Prefix{}, map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.77.0.12/30")}}, nil,
			"not set",
		},
		"no range, and its veth here with no address": {
			netip.Prefix{}, map[string][]netip.Prefix{"bw-3": nil}, nil, "not set",
		},
		"no range, and nothing of billet's": {
			netip.Prefix{}, map[string][]netip.Prefix{"br0": {netip.MustParsePrefix("10.77.4.0/24")}}, nil, "",
		},
		"no range, and could not tell": {
			netip.Prefix{}, nil, errors.New("netlink: permission denied"), "whether a workspace's veth is on this host",
		},
	} {
		err := checkWorkspacePool(tc.pool, held(tc.devices, tc.err), alias)

		switch {
		case tc.says == "" && err != nil:
			t.Errorf("%s: checkWorkspacePool = %v, want none refused", name, err)
		case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
			t.Errorf("%s: checkWorkspacePool = %v, want a refusal saying %q", name, err, tc.says)
		}
	}
}

// hostNamespaceID is the identity of the fake host's own network namespace.
const hostNamespaceID = 0x4242

// defaultRules is a host's three rules of its own, as `ip -4 -j rule show` lists them.
const defaultRules = `[{"priority":0,"src":"all","table":"local"},{"priority":32766,"src":"all","table":"main"},` +
	`{"priority":32767,"src":"all","table":"default"}]`

// A ROUTE IS JUDGED AS AN ADDRESS IS: one into the range is refused whatever table holds
// it, while a workspace veth's own, proved by its index's /30, is not; a catch-all is
// refused only where a policy rule looks in its table before the main one.
func TestAWorkspaceRangeShadowingARouteIsRefused(t *testing.T) {
	t.Parallel()

	const (
		// wg-quick's full tunnel, as iproute2 6.1.0 lists it (measured 2026-11-30).
		wgQuick = `[{"priority":0,"src":"all","table":"local"},` +
			`{"priority":32764,"src":"all","table":"main","suppress_prefixlen":0},` +
			`{"priority":32765,"not":null,"src":"all","fwmark":"0xca6c","table":"51820"},` +
			`{"priority":32766,"src":"all","table":"main"}]`
		// A cloud image's table per network card, chosen by that card's address.
		perCard = `[{"priority":0,"src":"all","table":"local"},{"priority":10001,"src":"10.0.1.5","table":"10001"},` +
			`{"priority":32766,"src":"all","table":"main"}]`
		// The same rule for an address this host does not hold.
		perOther = `[{"priority":10001,"src":"192.0.2.7","table":"10001"},{"priority":32766,"src":"all","table":"main"}]`
		// The per-card rule and a main lookup as systemd-networkd writes them, which ip
		// lists with the protocol that put them there (iproute2 6.1.0, 2026-11-30).
		networkd = `[{"priority":10001,"src":"10.0.1.5","table":"10001","protocol":"static"},` +
			`{"priority":20000,"src":"all","table":"main","suppress_prefixlen":0,"protocol":"static"},` +
			`{"priority":20001,"src":"all","table":"20001","protocol":"static"},{"priority":32766,"src":"all","table":"main"}]`
		// A mesh's table, looked in for every packet before the main one.
		mesh = `[{"priority":5270,"src":"all","table":"52"},{"priority":32766,"src":"all","table":"main"}]`
		// A VRF's rule (ip lists it with no table, iproute2 6.1.0, 2026-11-30): its table is
		// looked in for a reply arriving on a VRF's device, so it is could-not-tell.
		vrf = `[{"priority":1000,"src":"all","l3mdev":null},{"priority":32766,"src":"all","table":"main"}]`
		// A goto on a rule that names a table too, which the kernel follows all the same.
		gotoWithTable = `[{"priority":100,"src":"all","table":"main","goto":300},` +
			`{"priority":200,"src":"all","table":"main"},{"priority":300,"src":"all","table":"100"}]`
		// A main lookup that sets a /30 aside decides nothing for a veth.
		suppressed = `[{"priority":100,"src":"all","table":"main","suppress_prefixlen":30},` +
			`{"priority":200,"src":"all","table":"100"},{"priority":32766,"src":"all","table":"main"}]`
		// A jump past main, and one after it (iproute2 6.1.0 lists a goto with no table).
		gotoAhead = `[{"priority":100,"src":"all","goto":300},{"priority":200,"src":"all","table":"main"},` +
			`{"priority":300,"src":"all","table":"100"}]`
		gotoAfter = `[{"priority":200,"src":"all","table":"main"},{"priority":250,"src":"all","goto":300},` +
			`{"priority":300,"src":"all","table":"100"}]`
		// Every source but the host's own address: inverted, it matches what the internet sends.
		notOwn = `[{"priority":100,"not":null,"src":"10.0.1.5","table":"100"},{"priority":32766,"src":"all",` +
			`"table":"main"}]`
		// The veth's own address, which the workspace resolver answers from.
		fromVeth = `[{"priority":100,"src":"10.77.0.1","table":"100"},{"priority":32766,"src":"all","table":"main"}]`
		// A nop looks nothing up, with or without a table named.
		nop = `[{"priority":150,"src":"all","nop":null},{"priority":160,"src":"all","table":"100","nop":null},` +
			`{"priority":32766,"src":"all","table":"main"}]`
		// A lookup that sets a /1 aside, and one that keeps it.
		suppressOne = `[{"priority":160,"src":"all","table":"100","suppress_prefixlen":1},` +
			`{"priority":32766,"src":"all","table":"main"}]`
		suppressNone = `[{"priority":160,"src":"all","table":"100","suppress_prefixlen":0},` +
			`{"priority":32766,"src":"all","table":"main"}]`
		// Two rules for one table, the first setting a /1 aside and the second keeping it.
		suppressThenKeep = `[{"priority":160,"src":"all","table":"100","suppress_prefixlen":1},` +
			`{"priority":170,"src":"all","table":"100"},{"priority":32766,"src":"all","table":"main"}]`
		// A rule by a selector this does not know is counted.
		unknown = `[{"priority":100,"src":"all","ipproto":"tcp","table":"main"},{"priority":200,"src":"all",` +
			`"table":"100"},{"priority":32766,"src":"all","table":"main"}]`
	)

	for name, tc := range map[string]struct{ routes, rules, says string }{
		"the default, a VPN's catch-all pair, a veth's own and routes elsewhere": {
			`[{"dst":"default","dev":"eth0"},{"dst":"0.0.0.0/1","dev":"tun0"},{"dst":"128.0.0.0/1","dev":"tun0"},` +
				`{"dst":"10.77.0.4/30","dev":"bw-1"},{"dst":"10.77.0.5","dev":"bw-1","table":"local"},` +
				`{"dst":"10.77.0.7","dev":"bw-1","table":"local"},{"dst":"192.0.2.0/24","dev":"eth0"},` +
				`{"dst":"192.0.2.9","dev":"tun0"}]`, "", "",
		},
		"main named":                  {`[{"dst":"default","dev":"eth0","table":"main"}]`, "", ""},
		"a mesh's range in its table": {`[{"dst":"10.0.0.0/8","dev":"mesh0","table":"65743"}]`, "", "shadow"},
		"an address in the range":     {`[{"dst":"10.77.3.9","dev":"tun0"}]`, "", "shadow"},
		"a route ip could not tell":   {`[{"dst":"a route","dev":"eth0"}]`, "", "could not tell"},
		// A VETH'S OWN IS PROVED BY ITS /30, never by its device's name.
		"a veth's route past its /30": {`[{"dst":"10.77.8.0/24","dev":"bw-1"}]`, "", "shadow"},
		"a device named like a veth":  {`[{"dst":"10.77.0.4/30","dev":"bw-vpn"}]`, "", "shadow"},
		// A CATCH-ALL IN ANOTHER TABLE, by the rules that look in it.
		"wg-quick's full tunnel":         {`[{"dst":"default","dev":"wg0","table":"51820"}]`, wgQuick, ""},
		"a card's table, by its address": {`[{"dst":"default","dev":"ens6","table":"10001"}]`, perCard, ""},
		"a table by an address not held": {`[{"dst":"default","dev":"ens6","table":"10001"}]`, perOther, "before"},
		// A ROUTE THAT TAKES THE RANGE IS THE ANSWER, though a could-not-tell came first.
		"an unjudged catch-all, then a route into the range": {
			`[{"dst":"default","dev":"ens6","table":"10001"},{"dst":"10.77.0.0/16","dev":"mesh0","table":"65743"}]`,
			perOther, "shadow",
		},
		// A RULE FROM THE VETH'S OWN ADDRESS THAT SETS NOTHING ASIDE IS STILL CERTAIN.
		"the veth's own address, setting nothing aside": {
			`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`,
			`[{"priority":100,"src":"10.77.0.1","table":"100","suppress_prefixlen":0},` +
				`{"priority":32766,"src":"all","table":"main"}]`,
			"before",
		},
		// AND IN THE OTHER ORDER.
		"kept by an unjudged rule, then set aside by a sure one": {
			`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`,
			`[{"priority":150,"src":"all","fwmark":"0x1","table":"100"},` +
				`{"priority":160,"src":"all","table":"100","suppress_prefixlen":1},{"priority":32766,"src":"all","table":"main"}]`,
			"could not tell",
		},
		// A TABLE A RULE CERTAIN TO MATCH SETS ASIDE, AND AN UNJUDGED ONE KEEPS, is could
		// not tell.
		"set aside by a sure rule, kept by an unjudged one": {
			`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`,
			`[{"priority":150,"src":"all","table":"100","suppress_prefixlen":1},` +
				`{"priority":160,"src":"all","fwmark":"0x1","table":"100"},{"priority":32766,"src":"all","table":"main"}]`,
			"could not tell",
		},
		"networkd's rules": {
			`[{"dst":"default","dev":"ens6","table":"10001"},{"dst":"default","dev":"wg0","table":"20001"}]`, networkd, "",
		},
		"a mesh's exit, ahead of main":      {`[{"dst":"default","dev":"tailscale0","table":"52"}]`, mesh, "before"},
		"a VPN's catch-all ahead of main":   {`[{"dst":"0.0.0.0/1","dev":"tun0","table":"52"}]`, mesh, "before"},
		"a VRF's default":                   {`[{"dst":"default","dev":"vrf0","table":"10"}]`, vrf, "(l3mdev)"},
		"a main lookup setting a /30 aside": {`[{"dst":"default","dev":"eth1","table":"100"}]`, suppressed, "before"},
		"an unknown selector":               {`[{"dst":"default","dev":"eth1","table":"100"}]`, unknown, "before"},
		"through a device named like a veth": {
			`[{"dst":"default","dev":"bw-vpn","table":"52"}]`, mesh, "before",
		},
		"a goto ahead of main":  {`[{"dst":"default","dev":"eth1","table":"100"}]`, gotoAhead, "(goto)"},
		"a goto naming a table": {`[{"dst":"default","dev":"eth1","table":"100"}]`, gotoWithTable, "(goto)"},
		"a goto after main":     {`[{"dst":"default","dev":"eth1","table":"100"}]`, gotoAfter, ""},
		"an action ahead of main": {
			`[{"dst":"default","dev":"eth1","table":"100"}]`,
			`[{"priority":500,"src":"198.51.100.0","srclen":24,"action":"unreachable"},` +
				`{"priority":32766,"src":"all","table":"main"}]`,
			"",
		},
		"a rule naming no table this does not know": {
			`[]`, `[{"priority":500,"src":"all","flowlabel":"0x1"},{"priority":32766,"src":"all","table":"main"}]`,
			"not one this can follow",
		},
		"every source but the host's": {`[{"dst":"default","dev":"eth1","table":"100"}]`, notOwn, "before"},
		"the veth's own address":      {`[{"dst":"default","dev":"eth1","table":"100"}]`, fromVeth, "before"},
		"a nop":                       {`[{"dst":"default","dev":"eth1","table":"100"}]`, nop, ""},
		"a lookup setting a /1 aside": {`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`, suppressOne, ""},
		"a lookup keeping a /1":       {`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`, suppressNone, "before"},
		"one rule setting it aside, another keeping it": {
			`[{"dst":"0.0.0.0/1","dev":"tun0","table":"100"}]`, suppressThenKeep, "before",
		},
		"a /1 that misses the range": {`[{"dst":"128.0.0.0/1","dev":"tun0","table":"52"}]`, mesh, ""},
		// THE LOCAL TABLE IS LOOKED IN FIRST (priority 0), and a catch-all there wins.
		"a catch-all in the local table": {`[{"dst":"0.0.0.0/1","dev":"tun0","table":"local"}]`, "", "before"},
		// A THROW GOES ON TO THE NEXT RULE, wherever it is and whatever it covers; an
		// unreachable route ahead of main drops what it covers (iproute2 6.1.0's listing).
		// The local table's rule (a host's own, at priority 0) puts it ahead.
		"a throw catch-all in the local table": {
			`[{"type":"throw","dst":"default","table":"local","flags":[]}]`, "", "",
		},
		"a throw into the range ahead of main": {
			`[{"type":"throw","dst":"10.77.0.0/16","table":"52","flags":[]}]`, mesh, "",
		},
		// A THROW IN MAIN MORE SPECIFIC THAN A VETH'S /30 SENDS THE LOOKUP PAST MAIN, to a
		// later table's catch-all or to none.
		"a throw in main into the range": {
			`[{"type":"throw","dst":"10.77.0.2","flags":[]},{"dst":"default","dev":"eth0","table":"default"}]`, "",
			"shadow",
		},
		"a throw in main, named": {
			`[{"type":"throw","dst":"10.77.0.0/31","table":"main","flags":[]}]`, "", "shadow",
		},
		"a throw catch-all in main": {`[{"type":"throw","dst":"default","flags":[]}]`, "", ""},
		"an unreachable catch-all ahead of main": {
			`[{"type":"unreachable","dst":"0.0.0.0/1","table":"52","flags":[]}]`, mesh, "before",
		},
		"rules ip could not tell": {`[]`, `[{"priority":`, "could not tell"},
		"no rule looks in main":   {`[]`, `[{"priority":0,"src":"all","table":"local"}]`, "could not tell"},
	} {
		h := newHarness(t)
		h.p.pool = netip.MustParsePrefix("10.77.0.0/18")
		h.p.hostAddrs = func() (map[string][]netip.Prefix, error) {
			return map[string][]netip.Prefix{
				"ens6": {netip.MustParsePrefix("10.0.1.5/24")}, "bw-0": {netip.MustParsePrefix("10.77.0.1/30")},
			}, nil
		}

		w := &workspaceHost{aliases: map[string]string{}, routes: tc.routes, rules: tc.rules}

		h.mu.Lock()
		h.answer = w.answer
		h.mu.Unlock()

		err := h.p.checkPoolRoutes(t.Context())

		switch {
		case tc.says == "" && err != nil:
			t.Errorf("%s: checkPoolRoutes = %v, want none refused", name, err)
		case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
			t.Errorf("%s: checkPoolRoutes = %v, want a refusal saying %q", name, err, tc.says)
		}

		// A REFUSAL IS A VERDICT ONLY WHERE A ROUTE WAS READ THAT TAKES THE RANGE, through a
		// rule certain to see a workspace's reply; every other is could-not-tell.
		if routed := errors.Is(err, errRangeRouted); routed != verdicts[name] {
			t.Errorf("%s: checkPoolRoutes = %v, a verdict %v, want %v", name, err, routed, verdicts[name])
		}
	}
}

// verdicts are the route cases whose refusal is a route read that takes the range.
var verdicts = map[string]bool{
	"a mesh's range in its table": true, "an address in the range": true, "a veth's route past its /30": true,
	"a device named like a veth": true, "a mesh's exit, ahead of main": true, "a VPN's catch-all ahead of main": true,
	"a main lookup setting a /30 aside": true, "through a device named like a veth": true,
	"the veth's own address": true, "a lookup keeping a /1": true, "one rule setting it aside, another keeping it": true,
	"a catch-all in the local table": true, "an unreachable catch-all ahead of main": true, "an unknown selector": true,
	"a throw in main into the range": true, "a throw in main, named": true,
	"an unjudged catch-all, then a route into the range": true, "the veth's own address, setting nothing aside": true,
}

// A JAIL GONE BEFORE ITS VETH IS RECLAIMED BY ITS CLAIMS: the veth the tap's index names
// is deleted on the alias naming the jail, and only then is the index given back.
func TestAnOrphanedWorkspacesVethIsReclaimedOnItsAlias(t *testing.T) {
	t.Parallel()

	for alias, reclaimed := range map[string]bool{
		workspacenet.LinkAlias(theInstance):                   true,
		workspacenet.LinkAlias(provider.InstanceName("0000")): false,
	} {
		h := newHarness(t)
		w := &workspaceHost{aliases: map[string]string{"bw-3": alias}}
		h.p.linkAlias = w.linkAlias

		h.mu.Lock()
		h.refuse = w.observe(t)
		h.mu.Unlock()

		if err := os.MkdirAll(h.p.claimsDir("taps"), 0o700); err != nil {
			t.Fatal(err)
		}

		claim := filepath.Join(h.p.claimsDir("taps"), "bt-3")
		if taken, err := h.p.take(claim, theInstance); err != nil || !taken {
			t.Fatalf("claim bt-3: %v %v", taken, err)
		}

		if err := h.p.releaseOrphaned(t.Context(), resources{Tap: "bt-3"}, theInstance); err != nil {
			t.Fatalf("releaseOrphaned: %v", err)
		}

		_, still := w.aliases["bw-3"]
		_, claimErr := os.Stat(claim)

		if reclaimed && (still || !errors.Is(claimErr, os.ErrNotExist)) {
			t.Errorf("an orphan's own veth: still there %v, claim %v; want both gone", still, claimErr)
		}

		if !reclaimed && (!still || claimErr != nil) {
			t.Errorf("another microVM's veth: still there %v, claim %v; want both kept", still, claimErr)
		}
	}
}

// A WORKSPACE IS MEASURED ON THE HOST'S END OF ITS VETH, which carries all its traffic: its
// tap is in a namespace no read of the host's sees, and no bridge lease names it.
func TestAWorkspaceIsMeasuredOnItsVeth(t *testing.T) {
	root := referenceCgroupRoot(t)
	h, _, _ := workspaceHarness(t)
	withMounts(t, root)(h.p)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }
	h.p.processStart = func(int) (uint64, error) { return 1, nil }

	target, err := h.p.UsageTarget(t.Context(), theInstance)
	if err != nil {
		t.Fatalf("UsageTarget: %v", err)
	}

	if target.NetDevice != "bw-0" || !target.NetHostView || target.GuestMAC != "" || target.Bridge != "" {
		t.Errorf("a workspace is measured as %+v, want on bw-0 seen from the host, with no lease to learn", target)
	}
}

// A NODE GIVEN A WORKSPACE RANGE NEEDS WHAT MAKES A NAMESPACE, and one with none needs
// nothing more than it did.
func TestAWorkspaceNodeNeedsItsTools(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.lookPath = func(bin string) (string, error) {
		if bin == nsenterBinary {
			return "", errors.New("executable file not found in $PATH")
		}

		return "/usr/bin/" + bin, nil
	}

	if err := h.p.checkWorkspaceTools(); err != nil {
		t.Errorf("a node with no workspace range was refused: %v", err)
	}

	h.p.pool = netip.MustParsePrefix("10.77.0.0/18")

	if err := h.p.checkWorkspaceTools(); err == nil || !strings.Contains(err.Error(), "util-linux") {
		t.Errorf("a workspace node without nsenter: %v, want it refused naming util-linux", err)
	}
}

// A WORKSPACE WHOSE DHCP STOPPED IS SERVED AGAIN at the next look, and the namespace the
// stopped one held is let go.
func TestAWorkspaceWhoseDHCPStoppedIsServedAgain(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// ITS SOCKET FAILS, AS ONE DOES WHEN SOMETHING TAKES ITS DEVICE: serving stops.
	_, _, _, conns := ns.state()
	_ = conns[0].Close()

	w := h.p.workspaces.get(theInstance)

	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		t.Fatal("serving did not stop within 10s of its socket failing")
	}

	opened := 0
	again := &fakeNS{path: "/proc/77/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) {
		opened++

		return again, nil
	}
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if _, listened, _, _ := again.state(); len(listened) != 1 {
		t.Fatalf("a workspace whose DHCP stopped was served on %v, want once again", listened)
	}

	if closed, _, _, _ := ns.state(); !closed {
		t.Error("the stopped DHCP's namespace is still held beside the new one")
	}

	// AND IT IS DIALLED THROUGH THE NAMESPACE NOW HELD, marked ready.
	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace to a workspace served again: %v", err)
	}

	_ = conn.Close()

	if _, _, dialed, _ := again.state(); len(dialed) != 1 || opened != 1 {
		t.Errorf("a workspace served again was dialled %v with its VMM's namespace opened %d times; want once, "+
			"through the namespace held", dialed, opened)
	}
}

// recordClose has the namespace's closing recorded among the host's events.
func recordClose(w *workspaceHost, ns *fakeNS) {
	ns.mu.Lock()
	defer ns.mu.Unlock()

	ns.onClose = func() { w.event("namespace let go") }
}

// A TEARDOWN DELETES THE VETH WHILE IT STILL HOLDS THE NAMESPACE, so the delete is
// synchronous and the alias read from a device the kernel is not already unregistering;
// only then is the namespace let go.
func TestATeardownDeletesTheVethBeforeItLetsTheNamespaceGo(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	recordClose(w, ns)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if del, gone := w.at("del bw-0"), w.at("namespace let go"); del < 0 || gone < 0 || del > gone {
		t.Errorf("the veth was deleted at %d and the namespace let go at %d: %q", del, gone, w.events)
	}
}

// A TEARDOWN THAT CANNOT PROVE A VETH ITS OWN KEEPS ITS INDEX, through Destroy and not only
// the helper, and the claim it kept is not reaped while that veth is there: no launch is
// handed an index whose veth name somebody else holds.
func TestATeardownKeepsTheIndexOfAVethItCannotProve(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	w.mu.Lock()
	w.aliases["bw-0"] = workspacenet.LinkAlias(provider.InstanceName("0000"))
	w.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if w.at("del bw-0") >= 0 {
		t.Errorf("a veth another microVM's alias names was deleted: %q", w.events)
	}

	claim := filepath.Join(h.p.claimsDir("taps"), "bt-0")
	if _, err := os.Stat(claim); err != nil {
		t.Fatalf("the index of a veth billet could not prove its own was given back: %v", err)
	}

	if h.p.reapClaim(claim) {
		t.Error("the kept index was reaped while its veth is still there")
	}

	// GONE, IT IS FREE AGAIN.
	w.mu.Lock()
	delete(w.aliases, "bw-0")
	w.mu.Unlock()

	if !h.p.reapClaim(claim) {
		t.Error("the index was not reaped once its veth had gone")
	}
}

// A LAUNCH THAT FAILS ONCE ITS NAMESPACE EXISTS UNWINDS ALL OF IT: the veth deleted while
// the namespace is held, the namespace and its DHCP let go, the list taken off and the
// index given back.
func TestALaunchThatFailsAfterItsNamespaceUnwindsIt(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	recordClose(w, ns)
	want := publishWorkspaceGolden(t, h)

	h.mu.Lock()
	h.jailerErr = errors.New("the jailer refused")
	h.mu.Unlock()

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err == nil ||
		!strings.Contains(err.Error(), "the jailer refused") {
		t.Fatalf("Restore = %v, want the jailer's refusal", err)
	}

	if del, gone := w.at("del bw-0"), w.at("namespace let go"); del < 0 || gone < 0 || del > gone {
		t.Errorf("the veth was deleted at %d and the namespace let go at %d: %q", del, gone, w.events)
	}

	if _, _, _, conns := ns.state(); len(conns) != 1 || !conns[0].isClosed() {
		t.Error("the DHCP of a failed launch is still served")
	}

	if !w.kernel.holds("delete chain inet billet_egress_routed job_" + theInstance) {
		t.Errorf("the list of a failed launch was left on its veth's name: %q", w.kernel.all())
	}

	if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the index of a failed launch is still claimed: %v", err)
	}
}

// A VETH NAME SOMEBODY ELSE HOLDS IS LEFT ALONE, its own or its pending one: the launch is
// refused as a taken device, nothing under that name is deleted, what the launch made
// under the pending name is unmade at once and the namespace let go, and the index stays
// claimed, past the reaper too, so the next launch is not handed it until the device is
// gone.
func TestAVethNameSomebodyElseHoldsIsLeftAlone(t *testing.T) {
	t.Parallel()

	for held, made := range map[string]string{"bw-0": "bwp-0", "bwp-0": ""} {
		t.Run(held, func(t *testing.T) {
			t.Parallel()

			h, w, ns := workspaceHarness(t)
			want := publishWorkspaceGolden(t, h)

			w.mu.Lock()
			w.aliases[held] = "somebody's own device"
			w.mu.Unlock()

			if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); !errors.Is(err, errTapTaken) {
				t.Fatalf("Restore = %v, want a taken device", err)
			}

			if w.at("del "+held) >= 0 {
				t.Errorf("a device somebody else holds was deleted: %q", w.events)
			}

			if closed, _, _, _ := ns.state(); !closed {
				t.Error("the namespace of a launch refused a taken device is still held")
			}

			claim := filepath.Join(h.p.claimsDir("taps"), "bt-0")
			if _, err := os.Stat(claim); err != nil {
				t.Fatalf("the index of a taken veth name was given back: %v", err)
			}

			// WHAT THE LAUNCH MADE UNDER THE PENDING NAME IS UNMADE AT ONCE, from inside its
			// namespace, not left for the kernel's cleanup of a namespace let go.
			if made != "" {
				w.mu.Lock()
				_, left := w.aliases[made]
				w.mu.Unlock()

				if left || w.at("unmake "+made) < 0 {
					t.Errorf("the launch's own %s was left (%v): %q", made, left, w.events)
				}
			}

			if h.p.reapClaim(claim) {
				t.Fatal("the reaper gave back the index of a device somebody else holds")
			}

			w.mu.Lock()
			delete(w.aliases, held)
			w.mu.Unlock()

			if !h.p.reapClaim(claim) {
				t.Error("the index was not reaped once the device had gone")
			}
		})
	}
}

// A GOLDEN'S NETWORK A NAMESPACE HERE COULD NOT RECREATE IS REFUSED BEFORE ANYTHING IS
// CLAIMED: a subnet with no room for a guest, and one overlapping this node's range.
func TestAGoldensNetworkThisNodeCannotRecreateIsRefused(t *testing.T) {
	t.Parallel()

	for name, gateway := range map[string]string{
		"a /31":                     "172.31.0.56/31",
		"a subnet inside the range": "127.0.0.1/24",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, w, _ := workspaceHarness(t)
			dir := publish(t, h, "gold-1", 0o444)

			network := theGoldenNetwork()
			network.Gateway = gateway

			if name == "a subnet inside the range" {
				network.Address = "127.0.0.57"
			}

			want := writeCompatibility(t, h, dir, func(c *compatibility) { c.Network = network })

			if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); !errors.Is(err, errNotWorkspaceGolden) {
				t.Fatalf("Restore = %v, want the golden refused as no workspace's", err)
			}

			assertNothingClaimed(t, h)

			if w.at("veth") >= 0 {
				t.Errorf("a refused workspace made something: %q", w.events)
			}
		})
	}
}

// THE HOST'S RULES ARE PUT IN PLACE AT EVERY RESTORE, NEVER ONLY WHEN THEIR COUNT IS SHORT:
// a masquerade naming another range counts as whole.
func TestTheHostRulesArePutInPlaceAtEveryRestore(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	script, err := workspacenet.HostScript(workspacenet.HostRules{
		Pool: netip.MustParsePrefix("10.200.0.0/18"), StorageMark: egress.StorageMark,
	})
	if err != nil {
		t.Fatal(err)
	}

	w.mu.Lock()
	w.host = workspacenet.ScriptRules(script)
	w.mu.Unlock()

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if w.at("host rules") < 0 {
		t.Errorf("host rules counted whole were not put in place for this node's range: %q", w.events)
	}
}

// A SWEEP PUTS THE HOST'S RULES AROUND RUNNING WORKSPACES BACK when something took them.
func TestASweepPutsTheHostRulesBack(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	w.mu.Lock()
	w.host, w.events = nil, nil
	w.mu.Unlock()

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if w.at("host rules") < 0 {
		t.Errorf("a sweep with a workspace running did not put the host's rules back: %q", w.events)
	}
}

// NOR WHILE ANOTHER NODE OWNS THE NAMESPACE'S TABLES (#1197): the host's rules around
// workspaces are rewritten whole, so a node that does not own the tables leaves them be.
func TestASweepLeavesTheHostRulesToTheNodeThatOwnsTheTables(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	lock := filepath.Join(t.TempDir(), "egress.lock")

	owner := egress.NewHost(t.TempDir(), slog.Default(), egress.WithRunner(w.kernel.run),
		egress.WithExclusionFile(lock))
	t.Cleanup(owner.Close)
	owner.Prepare(t.Context())

	elsewhere := egress.NewHost(t.TempDir(), slog.Default(), egress.WithRunner(w.kernel.run),
		egress.WithExclusionFile(lock))
	t.Cleanup(elsewhere.Close)
	elsewhere.Prepare(t.Context())

	if err := elsewhere.Ready(); !errors.Is(err, egress.ErrExclusionHeld) {
		t.Fatalf("the second egress host's readiness = %v, want another owning the tables", err)
	}

	h.p.egress = elsewhere

	w.mu.Lock()
	w.host, w.events = nil, nil
	w.mu.Unlock()

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if w.at("host rules") >= 0 {
		t.Errorf("a sweep on a node that does not own the tables rewrote the host's rules: %q", w.events)
	}

	// NOR WHEN WHETHER IT MAY OWN THEM COULD NOT BE TOLD: tables another node owned last,
	// whose guest's device could not be read.
	owner.Close()

	unknown := egress.NewHost(t.TempDir(), slog.Default(), egress.WithRunner(w.kernel.run),
		egress.WithExclusionFile(lock),
		egress.WithLinkProbe(func(string) (bool, error) { return false, errors.New("netlink: no answer") }))
	t.Cleanup(unknown.Close)

	w.kernel.mu.Lock()
	w.kernel.guests = `{"nftables":[{"map":{"elem":[["bt-9",{"jump":{"target":"job_billet-fedcba9876543210"}}]]}}]}`
	w.kernel.mu.Unlock()

	unknown.Prepare(t.Context())

	if unknown.Owns() || unknown.Ready() == nil {
		t.Fatalf("an egress host that could not tell whether it may own the tables owns them: %v", unknown.Ready())
	}

	h.p.egress = unknown

	w.mu.Lock()
	w.host, w.events = nil, nil
	w.mu.Unlock()

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if w.at("host rules") >= 0 {
		t.Errorf("a sweep on a node that could not tell whether it owns the tables rewrote the host's rules: %q",
			w.events)
	}
}

// A WORKSPACE A NODE UPGRADED FIRECRACKER UNDER IS STILL SERVED AND REACHED: its jail is
// under the earlier build's directory, which only findJail looks in.
func TestAWorkspaceIsServedAcrossAFirecrackerUpgrade(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	h.p.workspaces.drop(theInstance)
	h.p.execName = "firecracker-v1.17.0"

	again := &fakeNS{path: "/proc/77/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) { return again, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if _, listened, _, _ := again.state(); len(listened) != 1 {
		t.Fatalf("a workspace under the earlier build's directory was served on %v, want once", listened)
	}
}

// A DIAL TO A WORKSPACE AN EARLIER PROCESS STARTED goes through its VMM's namespace, opened
// for the dial and let go after; a name that is not a lease's is refused.
func TestADialReachesAWorkspaceAnEarlierProcessStarted(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	h.p.workspaces.drop(theInstance)

	earlier := &fakeNS{path: "/proc/77/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) { return earlier, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace: %v", err)
	}

	_ = conn.Close()

	closed, _, dialed, _ := earlier.state()
	if len(dialed) != 1 || !closed {
		t.Errorf("the earlier process's workspace was dialed %v through a namespace closed %v; want once, then "+
			"let go", dialed, closed)
	}

	if _, err := h.p.DialWorkspace(t.Context(), "someone-elses-vm", 8080); err == nil ||
		!strings.Contains(err.Error(), "does not name a lease") {
		t.Errorf("DialWorkspace to a name that is not a lease's: %v", err)
	}
}

// IPv6 IS TURNED OFF IN THE NAMESPACE WHERE THE KERNEL HAS IT, and a kernel booted without
// it refuses nothing for it.
func TestTheNamespacesIPv6IsTurnedOffWhereItExists(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	for _, line := range []string{
		"nsenter --net=" + ns.path + " -- sysctl -q -w net.ipv4.ip_forward=1",
		"nsenter --net=" + ns.path + " -- sysctl -q -e -w net.ipv6.conf.all.disable_ipv6=1 " +
			"net.ipv6.conf.default.disable_ipv6=1",
	} {
		if !strings.Contains(h.everyArgument(), line) {
			t.Errorf("no command ran %q:\n%s", line, h.everyArgument())
		}
	}
}

// newWorkspaceProvider is a provider configured with a workspace range, on a host whose
// addresses are held.
func newWorkspaceProvider(t *testing.T, network string, held map[string][]netip.Prefix) error {
	t.Helper()

	base := t.TempDir()
	bin := filepath.Join(base, "firecracker-v1.16.1")

	if err := os.WriteFile(bin, []byte("#!/bin/true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(base, "firecracker")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}

	_, err := New(testDeployment, config.FirecrackerConfig{
		BinaryPath: link, JailerPath: filepath.Join(base, "jailer"), KernelImage: filepath.Join(base, "vmlinux"),
		ChrootBase: shortDir(t), Bridge: "br0", WorkspaceNetwork: network,
	}, &fakeDisk{device: "/dev/rbd0"}, withHostAddrs(func() (map[string][]netip.Prefix, error) { return held, nil }),
		withLinkAlias(func(string) (string, bool, error) { return workspacenet.LinkAlias(theInstance), true, nil }))

	return err
}

// A NODE REFUSES TO START ON A RANGE OVERLAPPING THIS HOST, OR ON ONE CHANGED UNDER A
// RUNNING WORKSPACE, whose veth would be left outside the masquerade.
func TestANodeRefusesARangeItCannotGiveOut(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		network string
		held    map[string][]netip.Prefix
		says    string
	}{
		"a bridge inside it": {
			"10.77.0.0/18", map[string][]netip.Prefix{"br0": {netip.MustParsePrefix("10.77.4.1/24")}}, "overlaps",
		},
		"a running workspace's veth outside it": {
			"10.77.0.0/18", map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.200.0.13/30")}},
			"destroy its workspace",
		},
		"its own veth in it": {
			"10.77.0.0/18", map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.77.0.13/30")}}, "",
		},
		// THE RANGE REMOVED UNDER A RUNNING WORKSPACE, and a node that never had one.
		"no range, and a running workspace's veth": {
			"", map[string][]netip.Prefix{"bw-3": {netip.MustParsePrefix("10.77.0.13/30")}}, "not set",
		},
		"no range, and nothing of billet's": {
			"", map[string][]netip.Prefix{"br0": {netip.MustParsePrefix("10.77.4.1/24")}}, "",
		},
	} {
		err := newWorkspaceProvider(t, tc.network, tc.held)

		switch {
		case tc.says == "" && err != nil:
			t.Errorf("%s: New = %v, want it to start", name, err)
		case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
			t.Errorf("%s: New = %v, want a refusal saying %q", name, err, tc.says)
		}
	}
}

// A NAMESPACE HELD BEFORE ITS VMM IS PROVED IS NO PERMISSION TO DIAL IT: from the moment
// it exists until a VMM runs in it (here, while the jailer runs and has written no pid), a
// dial is refused as not ready and never reaches the namespace, where the golden's address
// could leave by the uplink and reach whatever holds it elsewhere. Once the restore marks
// it ready, the dial goes through. A dial between the VMM's start and that mark goes
// through the VMM's namespace on its proof (TestAWorkspaceNotMarkedReadyIsDialledOnItsVMMsProof).
func TestANamespaceIsNotDialledUntilItsGuestRuns(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	var early error

	whileJailed := func() {
		if h.p.workspaces.get(theInstance) == nil {
			early = errors.New("no namespace was held while the jailer ran")

			return
		}

		conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
		if err == nil {
			_ = conn.Close()
			early = errors.New("a dial went through before the guest ran")
		} else if !errors.Is(err, provider.ErrWorkspaceNotRunning) {
			early = err
		}
	}

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want, whileJailed); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if early != nil {
		t.Fatal(early)
	}

	if _, _, dialed, _ := ns.state(); len(dialed) != 0 {
		t.Fatalf("the namespace was dialled %v before its guest ran", dialed)
	}

	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace once the guest runs: %v", err)
	}

	_ = conn.Close()
}

// A NODE WITH NO RANGE RUNS NO WORKSPACE, so a sweep asks nothing of one and puts no rules
// in place: New refuses such a node while a workspace's veth is on the host.
func TestASweepOnANodeWithNoRangeDoesNothing(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	h.p.workspaces.drop(theInstance)
	h.p.pool = netip.Prefix{}

	w.mu.Lock()
	w.events = nil
	w.mu.Unlock()

	again := &fakeNS{path: "/proc/77/ns/net"}
	h.p.openNS = func(int) (netNamespace, error) { return again, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	// THE NAMESPACE NOT OPENED AND NOT SERVED is what proves the sweep asked nothing: its
	// host rules could not be put in place for no range whether it asked or not.
	if _, listened, _, _ := again.state(); len(listened) != 0 {
		t.Errorf("a node with no range served a workspace's DHCP on %v", listened)
	}

	if closed, _, _, _ := ns.state(); !closed {
		t.Error("the dropped namespace is still held")
	}
}

// A DESTROY THAT FINDS NO JAIL LETS GO OF A NAMESPACE THIS PROCESS STILL HOLDS FOR IT, after
// its veth: no jail is no VMM to keep it for.
func TestADestroyThatFindsNoJailLetsTheNamespaceGo(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	recordClose(w, ns)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if err := os.RemoveAll(h.p.jailFor(theInstance).dir()); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if h.p.workspaces.get(theInstance) != nil {
		t.Error("a Destroy that found no jail kept its namespace")
	}

	if del, gone := w.at("del bw-0"), w.at("namespace let go"); del < 0 || gone < 0 || del > gone {
		t.Errorf("the veth was deleted at %d and the namespace let go at %d: %q", del, gone, w.events)
	}
}

// A WORKSPACE HELD AND NOT MARKED READY IS DIALLED THROUGH ITS VMM'S NAMESPACE once that VMM
// is proved, as an unwind that could not stop its VMM leaves one: a VMM in the namespace
// proves the tap and every rule. Without the proof it is "not yet", never "not one".
func TestAWorkspaceNotMarkedReadyIsDialledOnItsVMMsProof(t *testing.T) {
	t.Parallel()

	h, _, held := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	h.p.workspaces.get(theInstance).ready.Store(false)

	// THE VMM'S NAMESPACE IS THE ONE HELD, opened under another path as a real one is.
	heldID, err := held.Inode()
	if err != nil {
		t.Fatal(err)
	}

	vmms := &fakeNS{path: "/proc/77/ns/net", id: heldID}
	h.p.openNS = func(int) (netNamespace, error) { return vmms, nil }

	h.p.pidOwner = func(int, string) (bool, error) { return false, nil }

	if _, err := h.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
		t.Fatalf("DialWorkspace with no VMM proved = %v, want not ready", err)
	}

	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	// A PID PROVED WHOSE NAMESPACE IS THE HOST'S, a jailer not yet in --netns, is not a
	// workspace's: the golden's address there is a bridge guest's. The host's by its
	// identity, opened under another path as a real one is; and one whose identity cannot
	// be read is refused too. AND ONE THAT IS ANOTHER WORKSPACE'S, where the golden's
	// address is that workspace's guest: a namespace held is proved the VMM's.
	for says, other := range map[string]*fakeNS{
		"host's network namespace": {path: "/proc/77/ns/net", id: hostNamespaceID},
		"could not tell":           {path: "/proc/77/ns/net", idErr: errors.New("bad file descriptor")},
		"other than the one held":  {path: "/proc/78/ns/net", id: heldID + 1},
	} {
		h.p.openNS = func(int) (netNamespace, error) { return other, nil }

		if _, err := h.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err,
			provider.ErrWorkspaceNotRunning) || !strings.Contains(err.Error(), says) {
			t.Fatalf("DialWorkspace into a namespace (%s) = %v, want not ready", says, err)
		}

		if closed, _, dialed, _ := other.state(); len(dialed) != 0 || !closed {
			t.Errorf("%s: the namespace was dialled %v and closed %v; want never dialled, and let go", says, dialed,
				closed)
		}
	}

	// AND THE ONE HELD WHOSE IDENTITY CANNOT BE READ, as after a concurrent close: the VMM's
	// is fine, and still nothing is dialled.
	h.p.openNS = func(int) (netNamespace, error) { return vmms, nil }
	held.idErr = errors.New("use of closed file")

	if _, err := h.p.DialWorkspace(t.Context(), theInstance, 8080); !errors.Is(err, provider.ErrWorkspaceNotRunning) ||
		!strings.Contains(err.Error(), "from the one held") {
		t.Fatalf("DialWorkspace with the held namespace unreadable = %v, want not ready", err)
	}

	if _, _, dialed, _ := vmms.state(); len(dialed) != 0 {
		t.Fatalf("the VMM's namespace was dialled %v though the one held could not be told", dialed)
	}

	held.idErr = nil

	conn, err := h.p.DialWorkspace(t.Context(), theInstance, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace with its VMM proved: %v", err)
	}

	_ = conn.Close()

	if _, _, dialed, _ := vmms.state(); len(dialed) != 1 {
		t.Errorf("the VMM's namespace was dialled %v, want once", dialed)
	}

	if _, _, dialed, _ := held.state(); len(dialed) != 0 {
		t.Errorf("the namespace not marked ready was dialled %v", dialed)
	}
}

// A TEARDOWN JUDGES THE PENDING NAME AS IT JUDGES THE VETH'S: one carrying this microVM's
// alias is deleted, somebody else's is left and keeps the index, and one that cannot be
// read deletes nothing and keeps it.
func TestATeardownJudgesThePendingNameToo(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		alias            string
		aliasErr         error
		deleted, claimed bool
	}{
		"this microVM's":     {alias: workspacenet.LinkAlias(theInstance), deleted: true},
		"somebody else's":    {alias: "somebody's own device", claimed: true},
		"one it cannot read": {aliasErr: errors.New("permission denied"), claimed: true},
	} {
		h, w, _ := workspaceHarness(t)

		w.mu.Lock()
		w.aliases["bwp-0"] = tc.alias
		w.aliasErrs = map[string]error{"bwp-0": tc.aliasErr}
		w.mu.Unlock()

		// ONLY THE PENDING NAME'S READ FAILS, so a failure proves that read was made.
		keep, err := h.p.removeWorkspaceLink(t.Context(), "bt-0", theInstance)
		if (err != nil) != (tc.aliasErr != nil) || (err != nil && !strings.Contains(err.Error(), "bwp-0")) {
			t.Errorf("%s: removeWorkspaceLink = %v", name, err)
		}

		if deleted := w.at("del bwp-0") >= 0; deleted != tc.deleted {
			t.Errorf("%s: deleted %v, want %v: %q", name, deleted, tc.deleted, w.events)
		}

		if claimed := keep.Tap != ""; claimed != tc.claimed {
			t.Errorf("%s: kept the index %v, want %v", name, claimed, tc.claimed)
		}
	}
}

// A PAIR WHOSE NAME COULD NOT BE PUT ON IT IS DELETED FROM INSIDE ITS NAMESPACE, at once,
// and the index is given back; a delete that fails says so, and a taken device is still
// refused as taken, so the index stays out of the pool.
func TestAPairWithoutItsNameIsUnmadeFromInside(t *testing.T) {
	t.Parallel()

	t.Run("the alias refused", func(t *testing.T) {
		t.Parallel()

		h, w, _ := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		w.mu.Lock()
		w.aliasSetErr = errors.New("RTNETLINK answers: Operation not permitted")
		w.mu.Unlock()

		if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err == nil ||
			!strings.Contains(err.Error(), "name the veth bwp-0") {
			t.Fatalf("Restore = %v, want the alias's refusal", err)
		}

		if w.at("unmake bwp-0") < 0 {
			t.Errorf("the pair was not unmade from inside: %q", w.events)
		}

		if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the index of a pair unmade at once is still claimed: %v", err)
		}
	})

	// A LAUNCH CANCELLED RIGHT AFTER ITS VETH: its alias is never asked for on the dead
	// context, and the pair is unmade all the same, on a context of its own.
	t.Run("the launch cancelled", func(t *testing.T) {
		t.Parallel()

		h, w, _ := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		w.mu.Lock()
		w.afterVeth = cancel
		w.mu.Unlock()

		if _, err := h.p.Restore(ctx, aWorkspaceSpec(t), "gold-1", want); !errors.Is(err, context.Canceled) {
			t.Fatalf("Restore = %v, want it cancelled", err)
		}

		if w.at("unmake bwp-0") < 0 {
			t.Errorf("the pair of a cancelled launch was not unmade from inside: %q", w.events)
		}

		if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the index of a cancelled launch's unmade pair is still claimed: %v", err)
		}
	})

	t.Run("the rename refused and the delete failing", func(t *testing.T) {
		t.Parallel()

		h, w, ns := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		w.mu.Lock()
		w.aliases["bw-0"] = "somebody's own device"
		w.unmakeErr = errors.New("RTNETLINK answers: Device or resource busy")
		w.mu.Unlock()

		_, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want)
		if !errors.Is(err, errTapTaken) || !strings.Contains(err.Error(), "delete the veth bwp-0") {
			t.Fatalf("Restore = %v, want a taken device and the failed delete", err)
		}

		if w.at("del bw-0") >= 0 {
			t.Errorf("a device somebody else holds was deleted: %q", w.events)
		}

		if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); err != nil {
			t.Errorf("the index of a taken device was given back: %v", err)
		}

		// WHAT THE FAILED DELETE LEFT GOES WITH THE NAMESPACE, which is let go.
		if closed, _, _, _ := ns.state(); !closed {
			t.Error("the namespace of a pair the delete left is still held")
		}
	})

	// A MAKE THAT DID NOT ANSWER IS UNMADE FROM INSIDE all the same, since the kernel may
	// have made the pair; and "no such device" there is nothing made.
	t.Run("the make failing", func(t *testing.T) {
		t.Parallel()

		h, w, _ := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		h.mu.Lock()
		h.refuse = func(bin string, args []string) error {
			if bin == nsenterBinary && slices.Contains(args, "add") && slices.Contains(args, "veth") {
				return errors.New("signal: killed")
			}

			return w.observe(t)(bin, args)
		}
		h.mu.Unlock()

		if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err == nil ||
			!strings.Contains(err.Error(), "make the veth") || strings.Contains(err.Error(), "delete the veth") {
			t.Fatalf("Restore = %v, want the make's failure and no failed delete", err)
		}

		if !strings.Contains(h.everyArgument(), "-- ip link del dev "+workspacenet.Uplink) {
			t.Errorf("a make that did not answer was not unmade from inside:\n%s", h.everyArgument())
		}

		if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the index of a make that made nothing is still claimed: %v", err)
		}
	})
}

// lockedBuffer is a log's writer that more than one goroutine may write.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

// A SWEEP JUDGES THE ROUTES AGAIN with a workspace running, and says so when a route put in
// since its restore would take the range from its veths.
func TestASweepJudgesTheRoutesAgain(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	// THE LOG IS SET BEFORE THE RESTORE STARTS THE DHCP that reads it.
	logged := &lockedBuffer{}
	h.p.log = slog.New(slog.NewTextHandler(logged, nil))

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	running := []*provider.Instance{{Name: theInstance, Running: true}}
	h.p.KeepWorkspaces(t.Context(), running)

	if strings.Contains(logged.String(), "no longer leave the workspace range") {
		t.Fatalf("a sweep over routes that hold said they do not: %s", logged)
	}

	w.mu.Lock()
	w.routes = `[{"dst":"` + h.p.pool.String() + `","dev":"mesh0","table":"65743"}]`
	w.mu.Unlock()

	h.p.KeepWorkspaces(t.Context(), running)

	if !strings.Contains(logged.String(), "no longer leave the workspace range") {
		t.Errorf("a sweep did not say a route now takes the range from its veths: %s", logged)
	}

	// A LISTING THAT CANNOT BE READ IS SAID TO BE THAT, never a route that takes the range:
	// what this sweep adds to the log, which the DHCP goroutine holds too, so it is never
	// replaced.
	before := len(logged.String())

	w.mu.Lock()
	w.routes = `[{"dst":`
	w.mu.Unlock()

	h.p.KeepWorkspaces(t.Context(), running)

	if got := logged.String()[before:]; !strings.Contains(got, "could not tell whether this host's routes") ||
		strings.Contains(got, "no longer leave the workspace range") {
		t.Errorf("a sweep over a listing it could not read said: %s", got)
	}
}

// THE HOST'S RULES PROVED AGAIN LAST BEFORE THE JAILER GATE IT: rules that came short at
// that second proof start no VMM, and the launch is unwound, its veth with it.
func TestTheHostRulesProvedLastGateTheVMM(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	w.mu.Lock()
	w.shortHostLater = "inet billet_workspace forward"
	w.mu.Unlock()

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err == nil ||
		!strings.Contains(err.Error(), "put the host's rules in force") {
		t.Fatalf("Restore = %v, want the second proof of the host's rules refused", err)
	}

	if w.at("jailer") >= 0 {
		t.Errorf("a VMM was started though the host's rules came short: %q", w.events)
	}

	if w.at("del bw-0") < 0 {
		t.Errorf("the veth of a launch refused at the host's rules was left: %q", w.events)
	}
}

// A WORKSPACE IS ITS OWN KIND (provider.WorkloadWorkspace), refused before anything is
// made as a job that carries one, as a workspace that names none, and as one carrying a
// runner registration, which a workspace's VMM never has.
func TestAWorkspaceIsItsOwnKind(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*provider.Spec)
		says   string
	}{
		"a job carrying one": {func(s *provider.Spec) {
			s.Workload, s.JITConfig = provider.WorkloadJob, "jit"
		}, "carries a workspace but asks to run a job"},
		"one naming none":             {func(s *provider.Spec) { s.Workspace = nil }, "names none"},
		"one carrying a registration": {func(s *provider.Spec) { s.JITConfig = "jit" }, "runner registration"},
		"one naming a volume":         {func(s *provider.Spec) { s.Workspace.Volume = "ws-1-checkout" }, "with a volume"},
	} {
		h, w, _ := workspaceHarness(t)
		want := publishWorkspaceGolden(t, h)

		spec := aWorkspaceSpec(t)
		tc.change(&spec)

		if _, err := restoreWorkspace(t, h, spec, want); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Restore = %v, want a refusal saying %q", name, err, tc.says)
		}

		assertNothingClaimed(t, h)

		if w.at("veth") >= 0 {
			t.Errorf("%s: a refused workspace made something: %q", name, w.events)
		}
	}
}

// THE HOST'S RULES KEEP A WORKSPACE OUT OF THIS NODE'S BRIDGES, the storage mark's
// packets included, and a bridge whose subnet cannot be read refuses them rather than
// leave its guests out.
func TestTheHostRulesKeepWorkspacesOutOfTheBridges(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	h.p.cfg.UntrustedBridge = "br1"
	h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
		if name == "br1" {
			return netip.MustParsePrefix("172.30.0.1/24"), nil
		}

		return netip.MustParsePrefix("172.31.0.1/24"), nil
	}

	if err := h.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("ensureHostRules: %v", err)
	}

	w.mu.Lock()
	script := w.hostScript
	w.mu.Unlock()

	for _, net := range []string{"172.31.0.0/24", "172.30.0.0/24"} {
		if !strings.Contains(script, net) {
			t.Errorf("the host's rules keep workspaces out of no %s:\n%s", net, script)
		}
	}

	// A BRIDGE WHOSE SUBNET CANNOT BE READ refuses them, on a guard that proves the rest.
	unreadable := func(string) (netip.Prefix, error) { return netip.Prefix{}, errors.New("no such device") }
	readable := h.p.bridgeAddress
	h.p.bridgeAddress = unreadable

	if err := h.p.ensureHostRules(t.Context()); err == nil || !strings.Contains(err.Error(), "could not tell which guests") {
		t.Errorf("ensureHostRules with a bridge it cannot read = %v, want could-not-tell of the bridge", err)
	}

	h.p.bridgeAddress = readable
}

// THE HOST'S RULES ARE MADE ONLY WHILE THE ROLE'S GUARD KEEPS EVERY VETH OFF ITS STORAGE
// NETWORK BUT BY THE MARK, in the transaction that writes that network: a guard whose
// set has no drop for the veths, and a guard table that is not there, which nft answers
// as it answers a missing set, refuse them and leave the rules in force alone.
func TestTheHostRulesWaitForTheGuardsDropForEveryVeth(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)

	if err := h.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("ensureHostRules on a guard with no storage network: %v", err)
	}

	w.mu.Lock()
	applied := w.hostApplied
	w.mu.Unlock()

	set := `{"set":{"family":"inet","name":"storage_v4","table":"billet_guard","elem":[` +
		`{"prefix":{"addr":"198.51.100.0","len":24}}]}}`
	table := `{"table":{"family":"inet","name":"billet_guard"}},{"chain":{"family":"inet","table":"billet_guard",` +
		`"name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}}`
	drop := `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","comment":"` +
		egress.WorkspaceStorageUnmarkedComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"` + workspacenet.LinkPrefix + `*"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},"right":` + strconv.Itoa(int(egress.StorageMark)) + `}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},{"drop":null}]}}`

	for _, c := range []struct {
		name, listing, want string
	}{
		{"a storage network with its drop", `{"nftables":[` + table + `,` + set + `,` + drop + `]}`, ""},
		{"a storage network without", `{"nftables":[` + table + `,` + set + `]}`, egress.WorkspaceStorageUnmarkedComment},
		{"no guard table", "-", "could not read"},
	} {
		w.kernel.mu.Lock()
		w.kernel.guardTable = c.listing
		w.kernel.mu.Unlock()

		err := h.p.ensureHostRules(t.Context())

		w.mu.Lock()
		now := w.hostApplied
		w.mu.Unlock()

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: ensureHostRules = %v", c.name, err)
		case c.want == "" && now == applied:
			t.Errorf("%s: the host's rules were not applied", c.name)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) ||
			!strings.Contains(err.Error(), "could not tell that the host's guard")):
			t.Errorf("%s: ensureHostRules = %v, want a refusal naming %q", c.name, err, c.want)
		case c.want != "" && now != applied:
			t.Errorf("%s: the host's rules were applied on a guard that does not prove the veths' drop", c.name)
		}

		applied = now
	}
}

// A WORKSPACE RUNS ONLY WHERE IT IS TRUSTED, by its own rule as well as every restore's:
// the restore's refuses untrusted work first today, and this one holds if that changes.
func TestAWorkspaceIsRefusedUntrustedByItsOwnRule(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)

	spec := aWorkspaceSpec(t)
	spec.Trust = provider.TrustUntrusted

	_, err := h.p.checkWorkspace(t.Context(), spec, "gold-1", compatibility{Network: theGoldenNetwork()})
	if err == nil || !strings.Contains(err.Error(), "only where it is trusted") {
		t.Errorf("checkWorkspace with an untrusted spec = %v, want it refused", err)
	}
}

// A FORK STARTED BY AN EARLIER FIRECRACKER BINARY IS PROVED FROM ITS OWN JAIL: its jail is
// under that binary's directory, and its proof is read there, not refused for a jail the
// current binary's directory does not hold.
func TestAForkUnderAnEarlierBinarysDirectoryIsReadThere(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	current := h.p.jailFor(theInstance)
	earlier := jail{base: current.base, execName: "firecracker-v0.0.1", id: theInstance}

	if err := os.MkdirAll(filepath.Dir(earlier.dir()), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(current.dir(), earlier.dir()); err != nil {
		t.Fatal(err)
	}

	if err := h.p.provedFork(theInstance); err != nil {
		t.Errorf("a proved fork under an earlier binary's directory was refused: %v", err)
	}

	// ANOTHER DEPLOYMENT'S JAIL OF THAT NAME IS NOT READ, nor dialled.
	if err := os.WriteFile(earlier.ownerFile(), []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.p.provedFork(theInstance); err == nil {
		t.Error("another deployment's jail was read as this fork's proof")
	}

	if conn, err := h.p.DialGuest(t.Context(), theInstance, 5152); err == nil {
		_ = conn.Close()

		t.Error("another deployment's jail was dialled")
	}
}

// THE HOST'S RULES AROUND EVERY WORKSPACE REFUSE THE NETWORKS IT IS ON (#1320), its interfaces'
// and its link routes', beside the internal ranges, whatever a workspace's own chain holds: a
// public LAN is the host's neighbours, never the internet.
func TestTheHostRulesRefuseTheHostsNetworks(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t,
		egress.WithLocalAddresses(func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil
		}),
		egress.WithLinkRoutes(func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}, nil
		}))
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	w.mu.Lock()
	script := w.hostScript
	w.mu.Unlock()

	if !strings.Contains(script, "meta mark != 0xb1e80000 ip daddr { 10.0.0.0/8, 45.12.7.128/26, 100.64.0.0/10, "+
		"169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 203.0.114.0/24 } counter drop") {
		t.Errorf("the host's rules do not refuse its networks beside the internal ranges:\n%s", script)
	}
}

// NETWORKS THAT CANNOT BE READ NEVER WRITE THE HOST'S RULES FROM A GUESS (#1320): rules in force
// stay as they are, rules that are gone come back without the host's networks, and either way the
// caller is refused.
func TestTheHostRulesWithTheHostsNetworksUnread(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		failed bool
	)

	h, w, _ := workspaceHarness(t, egress.WithLinkRoutes(func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		if failed {
			return nil, errors.New("netlink is busy")
		}

		return []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}, nil
	}))
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	mu.Lock()
	failed = true
	mu.Unlock()

	w.mu.Lock()
	applied := w.hostApplied
	w.mu.Unlock()

	// IN FORCE: left as they are.
	if err := h.p.ensureHostRules(t.Context()); err == nil || !strings.Contains(err.Error(), "which networks this host is on") {
		t.Errorf("the host's rules with its networks unread answered %v, want refused", err)
	}

	w.mu.Lock()
	again := w.hostApplied
	w.mu.Unlock()

	if again != applied {
		t.Errorf("host rules in force were written again from networks that could not be read")
	}

	// GONE: back, without the host's networks.
	w.mu.Lock()
	w.host = workspacenet.RuleCounts{}
	w.mu.Unlock()

	if err := h.p.ensureHostRules(t.Context()); err == nil {
		t.Error("the host's rules with its networks unread were taken for written")
	}

	w.mu.Lock()
	script, after := w.hostScript, w.hostApplied
	w.mu.Unlock()

	if after != applied+1 {
		t.Fatalf("host rules that were gone were not put back (applied %d, then %d)", applied, after)
	}

	if strings.Contains(script, "203.0.114.0/24") || !strings.Contains(script, "ip daddr { 10.0.0.0/8, 100.64.0.0/10, "+
		"169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 } counter drop") {
		t.Errorf("host rules put back with the networks unread hold:\n%s", script)
	}
}
