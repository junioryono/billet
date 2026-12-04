//go:build linux

package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/realsandbox"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/workspacenet"
)

// TWO WORKSPACES' NETWORKS, MADE BY THE PROVIDER'S OWN PATH ON A REAL KERNEL (#510).
//
// Everything a namespaced restore makes before its VMM is made here by
// makeWorkspaceNetwork, with the real runner, the real egress host and real nftables:
// the namespace, the veth and its alias, the addresses, the guest's list on the host's
// end, the namespace's rules proved from the kernel's listing, the host's rules around
// every workspace, and the guest's DHCP. Only the guest is a stand-in: a tap carries
// frames only for a process holding it, and no VMM runs here, so the guest is a network
// namespace of its own on a veth named as the tap would be (guestLink), holding the
// golden's address and hardware address, as a fork resumes holding them.
//
// It proves what the issue is done on: a connection the relay opens (DialWorkspace)
// reaches the guest's preview port and no other, and another workspace's guest, a peer
// on the physical network and the host's own processes are all refused. And the rest of
// what the namespace is for: the guest's egress is its list, its DNS answered by its own
// resolver, its DHCP renewal granted the golden's address, and a teardown leaves no veth
// and no namespace behind.
//
// IT CHANGES ROUTES, FIREWALL TABLES AND SYSCTLS, so it runs itself in a sandbox of its own
// (internal/realsandbox, #1299), whose `ip netns exec` gives it a sysfs of its own too, which
// a teardown reads a veth's alias in, and whose namespaces' names carry the sandbox's tag:
// `sudo BILLET_TEST_WORKSPACENET_NETNS=1 go test -run ^TestRealWorkspaceNetworks$
// ./internal/provider/firecracker`, in the machine's own namespace. It needs root, ip,
// nsenter, sysctl, nft and what a sandbox needs.
func TestRealWorkspaceNetworks(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	n, ok := newRealWorkspaceNet(t)
	if !ok {
		return
	}

	a := n.workspace(t, "a", provider.InstanceName("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5"))
	b := n.workspace(t, "b", provider.InstanceName("b5b5b5b5b5b5b5b5b5b5b5b5b5b5b5b5"))

	// THE CONTROLS: the peer is routed to the host, and each guest answers on its preview
	// port, so a refusal below is the rules' and not a broken path.
	n.mustConnect(t, n.peerNS, netip.AddrPortFrom(n.hostPeerAddr, 9000), "the peer to the host")

	for _, w := range []*realWorkspace{a, b} {
		if got := n.relay(t, w, 8080); got != w.tag {
			t.Fatalf("the relay reached %q through %s's preview port, want %q", got, w.tag, w.tag)
		}

		// AND OVER A RELAY CHANNEL (#511), as the plane reaches it: a stream opened on a
		// channel the node's side accepts by dialling the workspace, so the bytes cross
		// the multiplexer as well as the namespace.
		if got := n.relayOverChannel(t, w, 8080); got != w.tag {
			t.Fatalf("a relay stream reached %q through %s's preview port, want %q", got, w.tag, w.tag)
		}
	}

	// THE RELAY REACHES NO OTHER PORT: refused before a socket by DialWorkspace, and by
	// the namespace's own rule for a socket opened there to any other port.
	if _, err := n.p.DialWorkspace(t.Context(), a.name, 2222); !errors.Is(err, provider.ErrPortNotPermitted) {
		t.Errorf("DialWorkspace to a port that is not a preview port: %v", err)
	}

	if err := dialFrom(t, a.net.ns, netip.AddrPortFrom(a.guest, 2222)); err == nil {
		t.Error("a socket opened in the namespace reached a port that is not a preview port")
	}

	// NOTHING ELSE REACHES A WORKSPACE: another workspace's guest, a peer on the physical
	// network, the host's own processes. AT A LISTENER THAT ANSWERS, inside the workspace's
	// namespace on its end of the veth, so a refusal is the rules' and not a port nobody
	// holds; the control is a connection to it from inside the namespace.
	target := netip.AddrPortFrom(a.link.NamespaceAddr.Addr(), 8080)
	stopListening := listenInNamespace(t, a.net.ns, target, "namespace")

	if err := dialFrom(t, a.net.ns, target); err != nil {
		t.Fatalf("control: the namespace's own listener from inside it: %v", err)
	}

	n.mustNotConnect(t, b.guestNS, target, "another workspace's guest")

	// AND IT IS THE HOST THAT REFUSES THEM, not only the namespace behind it: the host's
	// own rule counts each attempt.
	forward, output := hostCounter(t, "forward"), hostCounter(t, "output")

	n.mustNotConnect(t, n.peerNS, target, "a peer on the physical network")

	if got := hostCounter(t, "forward"); got <= forward {
		t.Errorf("the host's forward rule counted %d new connections toward a workspace, then %d: it did not refuse "+
			"the peer", forward, got)
	}

	n.mustNotConnect(t, "", target, "the host's own process")

	if got := hostCounter(t, "output"); got <= output {
		t.Errorf("the host's output rule counted %d, then %d: it did not refuse the host's own process", output, got)
	}

	n.layers(t, a, target)

	// THE GUEST'S EGRESS IS ITS LIST: a name on it resolves through its own resolver and
	// its answer is reached; an address nothing answered is refused.
	if addr, err := n.resolve(t, a.guestNS); err != nil || addr != realWorkspaceAllowed {
		t.Fatalf("the guest resolved allowed.test to %s (%v), want %s", addr, err, realWorkspaceAllowed)
	}

	n.mustConnect(t, a.guestNS, netip.AddrPortFrom(realWorkspaceAllowed, 443), "the guest to an address its list admitted")
	n.mustNotConnect(t, a.guestNS, netip.AddrPortFrom(realWorkspaceHardcoded, 443), "the guest to an address nothing admitted")

	// AN INTERNAL RANGE IS NOT REACHED THOUGH THE LIST NAMES IT: the workspace's own chain
	// refuses it at once, a reset and not a timeout, so a connect fails as any refusal of
	// its list does. The control is the host's own process reaching the same listener.
	private := netip.AddrPortFrom(realWorkspacePrivate, 443)
	n.mustConnect(t, "", private, "control: the host to an internal address")

	// AND COUNTED AS THIS WORKSPACE'S REFUSAL, by its own chain's counter.
	key := strings.TrimPrefix(egressVerdict(t, a.link.Host), "jump job_")
	denied := egressDenied(t, key)

	if err := dialIn(t, a.guestNS, private); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("the guest to an internal range its list names: %v, want it reset by its chain", err)
	}

	if got := egressDenied(t, key); got <= denied {
		t.Errorf("A's own refusals counted %d, then %d: its chain did not count the internal range", denied, got)
	}

	// AND THE HOST'S RULES REFUSE IT ALONE, with A's list off its veth: a fresh connection
	// is counted by their rule for internal ranges, and one held from before they were in
	// force is ended once they are, while one to a public address goes on. Both held ones
	// are opened with the host's tables gone too (the controls). Everything is put back.
	verdict := egressVerdict(t, a.link.Host)

	t.Cleanup(func() {
		lasting := context.WithoutCancel(t.Context())

		if err := n.p.ensureHostRules(lasting); err != nil {
			t.Errorf("put the host's rules back: %v", err)
		}

		if now, err := egressVerdictOf(lasting, a.link.Host); err == nil && now == "" {
			if err := run("nft", "add", "element", "inet", "billet_egress_routed", "guests",
				fmt.Sprintf("{ %q : %s }", a.link.Host, verdict)); err != nil {
				t.Errorf("put A's list back on its veth: %v", err)
			}
		}
	})

	sh(t, "nft", "delete", "element", "inet", "billet_egress_routed", "guests", fmt.Sprintf("{ %q }", a.link.Host))

	internal := internalRangesCounter(t)
	n.mustNotConnect(t, a.guestNS, private, "the guest to an internal range, past the host's rules alone")

	if got := internalRangesCounter(t); got <= internal {
		t.Errorf("the host's rule for internal ranges counted %d, then %d: it did not refuse the guest", internal, got)
	}

	for _, table := range workspacenet.HostTables() {
		family, name, _ := strings.Cut(table, " ")
		sh(t, "nft", "delete", "table", family, name)
	}

	heldPrivate := holdIn(t, a.guestNS, netip.AddrPortFrom(realWorkspacePrivate, realWorkspaceEchoPort))
	heldPublic := holdIn(t, a.guestNS, netip.AddrPortFrom(realWorkspaceAllowed, realWorkspaceEchoPort))

	if !echoes(heldPrivate, "before") || !echoes(heldPublic, "before") {
		t.Fatal("control: a connection held with neither the list nor the host's rules did not echo")
	}

	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("put the host's rules back: %v", err)
	}

	if echoes(heldPrivate, "after") {
		t.Error("a connection into an internal range opened before the host's rules went on once they were in force")
	}

	if !echoes(heldPublic, "after") {
		t.Error("a connection to a public address was ended by putting the host's rules back")
	}

	if err := run("nft", "add", "element", "inet", "billet_egress_routed", "guests",
		fmt.Sprintf("{ %q : %s }", a.link.Host, verdict)); err != nil {
		t.Fatalf("put A's list back on its veth: %v", err)
	}

	// AND NOTHING OF THE HOST'S BUT ITS RESOLVER.
	n.mustNotConnect(t, a.guestNS, netip.AddrPortFrom(n.hostPeerAddr, 9000), "the guest to the host")

	// ITS DHCP RENEWAL IS GRANTED THE GOLDEN'S ADDRESS, renewing and rebinding.
	for _, broadcast := range []bool{false, true} {
		if err := renew(t, a.guestNS, broadcast); err != nil {
			t.Errorf("a DHCP renewal (broadcast %v): %v", broadcast, err)
		}
	}

	// A TEARDOWN LEAVES NO VETH AND NO NAMESPACE, in a teardown's order: the veth deleted
	// while the namespace is held, then the namespace let go, and once nothing holds it
	// (the test's own listener included) it goes, and the guest's end of its link with it.
	stopListening()

	if keep, err := n.p.removeWorkspaceLink(t.Context(), a.res.Tap, a.name); err != nil || keep.Tap != "" {
		t.Fatalf("removeWorkspaceLink: keep %+v, %v", keep, err)
	}

	n.p.workspaces.drop(a.name)

	if run("ip", "link", "show", "dev", a.link.Host) == nil {
		t.Errorf("%s is still on the host", a.link.Host)
	}

	deadline := time.Now().Add(10 * time.Second)
	for run("ip", "-n", a.guestNS, "link", "show", "dev", "eth0") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the workspace's namespace outlived its handle by 10 s: the guest's link is still there")
		}

		time.Sleep(100 * time.Millisecond)
	}

	// AND THE OTHER WORKSPACE IS UNTOUCHED.
	if got := n.relay(t, b, 8080); got != b.tag {
		t.Errorf("after a's teardown, b answered %q", got)
	}
}

// The addresses the outside world holds: one the list's name answers, one nothing does.
var (
	realWorkspaceAllowed   = netip.MustParseAddr("203.0.113.10")
	realWorkspaceHardcoded = netip.MustParseAddr("203.0.113.20")
	// realWorkspacePrivate is an internal address the list names by its range, which the
	// host refuses a workspace whatever its list says, as the guard refuses a bridge guest.
	realWorkspacePrivate = netip.MustParseAddr("192.168.77.10")
	// realWorkspaceEchoPort echoes each line back, for a connection held across a change
	// of the rules.
	realWorkspaceEchoPort uint16 = 444
	realWorkspaceGateway         = netip.MustParsePrefix("172.31.0.1/24")
	realWorkspaceGuest           = netip.MustParseAddr("172.31.0.57")
)

const realWorkspaceGuestMAC = "02:00:00:00:00:07"

// realWorkspaceNet is the host the workspaces are made on: a provider and egress host,
// an outside world, a peer, and the resolver the guests' resolvers ask.
type realWorkspaceNet struct {
	p            *Provider
	hostPeerAddr netip.Addr
	peerNS       string
	// tag is the sandbox's, which every namespace this makes carries.
	tag string
}

// layers proves each layer refuses on its own, the host's rules and the namespace's,
// both at a listener on the namespace's end of the veth (the namespace's input) and at the
// guest's own (the namespace's forward, reached by a route this test adds).
//
// A's list is taken off its veth for the length of it: it judges every packet the veth
// brings the host, a reply included, and would refuse the listener's answer to the peer
// and to the host whatever the layer under test did. With it and both layers off, the
// peer and the host connect, which is the control that makes each refusal the layer's.
// Everything is put back, on the way out by a cleanup too.
func (n *realWorkspaceNet) layers(t *testing.T, a *realWorkspace, target netip.AddrPort) {
	t.Helper()

	rec, err := a.res.Workspace.parse()
	if err != nil {
		t.Fatal(err)
	}

	// A CLEANUP RUNS AFTER THE TEST'S CONTEXT ENDS, and puts things back all the same.
	lasting := context.WithoutCancel(t.Context())

	// EACH PART PUT BACK WHATEVER BECAME OF THE OTHER.
	putBack := func() error {
		var errs []error

		in := []string{"--net=" + a.net.ns.Path(), "--"}
		if err := n.p.applyNamespaceRules(lasting, n.p.jailFor(a.name), a.res, rec, in); err != nil {
			errs = append(errs, fmt.Errorf("put the namespace's rules back: %w", err))
		}

		if err := n.p.ensureHostRules(lasting); err != nil {
			errs = append(errs, fmt.Errorf("put the host's rules back: %w", err))
		}

		return errors.Join(errs...)
	}

	verdict := egressVerdict(t, a.link.Host)
	reattach := func() error {
		return run("nft", "add", "element", "inet", "billet_egress_routed", "guests",
			fmt.Sprintf("{ %q : %s }", a.link.Host, verdict))
	}

	guest := netip.AddrPortFrom(a.guest, 8080)

	// ONLY WHAT A STOP PART WAY THROUGH LEFT: once put back, the test goes on to tear A
	// down, and its namespace is not there to put anything into.
	restored := false

	t.Cleanup(func() {
		if restored {
			return
		}

		if err := run("ip", "route", "del", a.guest.String()+"/32"); err != nil {
			t.Logf("the test's route to the guest was not there to delete: %v", err)
		}

		if err := putBack(); err != nil {
			t.Error(err)
		}

		switch now, err := egressVerdictOf(lasting, a.link.Host); {
		case err != nil:
			t.Errorf("could not tell whether A's list is on its veth: %v", err)
		case now == "":
			if err := reattach(); err != nil {
				t.Errorf("put A's list back on its veth: %v", err)
			}
		}
	})

	sh(t, "nft", "delete", "element", "inet", "billet_egress_routed", "guests", fmt.Sprintf("{ %q }", a.link.Host))
	sh(t, "ip", "route", "add", a.guest.String()+"/32", "via", a.link.NamespaceAddr.Addr().String(), "dev", a.link.Host)

	// THE HOST'S RULES ALONE, the namespace's taken away.
	sh(t, "nsenter", "--net="+a.net.ns.Path(), "--", "nft", "delete", "table", "inet", "billet_ws")

	forward, output := hostCounter(t, "forward"), hostCounter(t, "output")

	n.mustNotConnect(t, n.peerNS, target, "a peer, past the host's rules alone")
	n.mustNotConnect(t, "", target, "the host's own process, past the host's rules alone")
	n.mustNotConnect(t, "", guest, "the host's own process to the guest, past the host's rules alone")

	if got := hostCounter(t, "forward"); got <= forward {
		t.Errorf("with the host's rules alone, their forward rule counted %d, then %d", forward, got)
	}

	if got := hostCounter(t, "output"); got <= output {
		t.Errorf("with the host's rules alone, their output rule counted %d, then %d", output, got)
	}

	// THE CONTROL: neither layer, and everything connects.
	for _, table := range workspacenet.HostTables() {
		family, name, _ := strings.Cut(table, " ")
		sh(t, "nft", "delete", "table", family, name)
	}

	n.mustConnect(t, n.peerNS, target, "a peer, with neither layer")
	n.mustConnect(t, "", target, "the host's own process, with neither layer")
	n.mustConnect(t, "", guest, "the host's own process to the guest, with neither layer")

	// THE NAMESPACE'S RULES ALONE.
	in := []string{"--net=" + a.net.ns.Path(), "--"}
	if err := n.p.applyNamespaceRules(t.Context(), n.p.jailFor(a.name), a.res, rec, in); err != nil {
		t.Fatalf("put the namespace's rules back: %v", err)
	}

	n.mustNotConnect(t, n.peerNS, target, "a peer, past the namespace's rules alone")
	n.mustNotConnect(t, "", target, "the host's own process, past the namespace's rules alone")
	n.mustNotConnect(t, "", guest, "the host's own process to the guest, past the namespace's rules alone")

	sh(t, "ip", "route", "del", a.guest.String()+"/32")

	if err := putBack(); err != nil {
		t.Fatal(err)
	}

	if err := reattach(); err != nil {
		t.Fatalf("put A's list back on its veth: %v", err)
	}

	restored = true
}

// egressVerdict is the verdict the egress table's map holds for a veth, or "" for none.
func egressVerdict(t *testing.T, link string) string {
	t.Helper()

	verdict, err := egressVerdictOf(t.Context(), link)
	if err != nil {
		t.Fatal(err)
	}

	return verdict
}

// egressVerdictOf is egressVerdict for a caller that goes on after a failure, as a cleanup
// does.
func egressVerdictOf(ctx context.Context, link string) (string, error) {
	out, err := exec.CommandContext(ctx, "nft", "-j", "list", "map", "inet", "billet_egress_routed",
		"guests").Output()
	if err != nil {
		return "", fmt.Errorf("list the egress table's map: %w", err)
	}

	var listed struct {
		Nftables []struct {
			Map *struct {
				Elem [][]json.RawMessage `json:"elem"`
			} `json:"map"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &listed); err != nil {
		return "", fmt.Errorf("read the egress table's map: %w", err)
	}

	for _, entry := range listed.Nftables {
		if entry.Map == nil {
			continue
		}

		for _, elem := range entry.Map.Elem {
			var key string
			if len(elem) != 2 || json.Unmarshal(elem[0], &key) != nil || key != link {
				continue
			}

			var v struct {
				Jump *struct {
					Target string `json:"target"`
				} `json:"jump"`
			}

			if err := json.Unmarshal(elem[1], &v); err != nil || v.Jump == nil {
				return "", fmt.Errorf("the egress table's verdict for %s is %s, not a jump", link, elem[1])
			}

			return "jump " + v.Jump.Target, nil
		}
	}

	return "", nil
}

// realWorkspace is one workspace made by the provider, and its stand-in guest.
type realWorkspace struct {
	tag, name, guestNS string
	res                resources
	link               workspacenet.Link
	guest              netip.Addr
	net                *workspaceNet
}

func newRealWorkspaceNet(t *testing.T) (*realWorkspaceNet, bool) {
	t.Helper()

	if os.Getenv("BILLET_TEST_WORKSPACENET_NETNS") != "1" {
		t.Skip("set BILLET_TEST_WORKSPACENET_NETNS=1, as root in the machine's own namespace, to make real " +
			"workspace networks in a sandbox of their own")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	for _, bin := range []string{"ip", "nsenter", "sysctl", "nft"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed: %v", bin, err)
		}
	}

	// EVERYTHING ABOVE SKIPS BEFORE ANY SANDBOX IS MADE.
	sandbox, ok := realsandbox.Enter(t)
	if !ok {
		return nil, false
	}

	tag := sandbox.Tag()
	outside := "ws-outside-" + tag
	n := &realWorkspaceNet{hostPeerAddr: netip.MustParseAddr("198.18.0.1"), peerNS: "ws-peer-" + tag, tag: tag}

	// EACH NAME TAKEN AWAY ONLY ONCE THIS RUN HAS MADE IT, the namespaces' in the run's
	// /run/netns among them: an add refused because the name is held fails, and leaves it.
	made := func(gone []string, args ...string) {
		t.Helper()
		sh(t, args...)
		t.Cleanup(func() { _ = run(gone...) }) //nolint:errcheck // what this run made, if it is still there
	}

	sh(t, "ip", "link", "set", "lo", "up")
	sh(t, "sysctl", "-qw", "net.ipv4.ip_forward=1")

	// THE TRUSTED BRIDGE, holding the address every guest's resolver asks: here a dummy,
	// with a resolver of the test's own on it.
	made([]string{"ip", "link", "del", "wsbr0"}, "ip", "link", "add", "wsbr0", "type", "dummy")
	sh(t, "ip", "addr", "add", realWorkspaceGateway.String(), "dev", "wsbr0")
	sh(t, "ip", "link", "set", "wsbr0", "up")
	serveDNS(t, netip.AddrPortFrom(realWorkspaceGateway.Addr(), 53))

	// THE OUTSIDE WORLD, routed to through the host.
	made([]string{"ip", "netns", "del", outside}, "ip", "netns", "add", outside)
	made([]string{"ip", "link", "del", "wsup"}, "ip", "link", "add", "wsup", "type", "veth", "peer", "name", "wan",
		"netns", outside)
	sh(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wsup")
	sh(t, "ip", "link", "set", "wsup", "up")
	sh(t, "ip", "-n", outside, "addr", "add", "192.0.2.2/24", "dev", "wan")
	sh(t, "ip", "-n", outside, "link", "set", "wan", "up")
	sh(t, "ip", "-n", outside, "link", "set", "lo", "up")
	sh(t, "ip", "-n", outside, "route", "add", "default", "via", "192.0.2.1")

	for _, a := range []netip.Addr{realWorkspaceAllowed, realWorkspaceHardcoded, realWorkspacePrivate} {
		sh(t, "ip", "-n", outside, "addr", "add", a.String()+"/32", "dev", "lo")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.2.2")
		listenIn(t, outside, netip.AddrPortFrom(a, 443), "outside")
		echoIn(t, outside, netip.AddrPortFrom(a, realWorkspaceEchoPort))
	}

	// A PEER ON THE PHYSICAL NETWORK, which routes to the workspace range through the host.
	made([]string{"ip", "netns", "del", n.peerNS}, "ip", "netns", "add", n.peerNS)
	made([]string{"ip", "link", "del", "wspeer"}, "ip", "link", "add", "wspeer", "type", "veth", "peer", "name", "eth0",
		"netns", n.peerNS)
	sh(t, "ip", "addr", "add", n.hostPeerAddr.String()+"/24", "dev", "wspeer")
	sh(t, "ip", "link", "set", "wspeer", "up")
	sh(t, "ip", "-n", n.peerNS, "addr", "add", "198.18.0.2/24", "dev", "eth0")
	sh(t, "ip", "-n", n.peerNS, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", n.peerNS, "link", "set", "lo", "up")
	sh(t, "ip", "-n", n.peerNS, "route", "add", "10.231.0.0/18", "via", n.hostPeerAddr.String())
	listenIn(t, "", netip.AddrPortFrom(n.hostPeerAddr, 9000), "host")

	// THE ROLE'S GUARD, the rule the egress host needs to be ready.
	guard := fmt.Sprintf("add table inet billet_guard\n"+
		"add chain inet billet_guard input { type filter hook input priority filter; policy accept; }\n"+
		"add rule inet billet_guard input iifname \"wsbr0\" ct status dnat ct original proto-dst 53 accept comment %q\n",
		egress.GuardRuleComment)

	// ITS RULE ALONE TAKEN AWAY, by the handle the kernel echoed: the table and chain are the
	// sandbox's own, a held one's guard among them, and stay.
	cmd := exec.CommandContext(t.Context(), "nft", "-e", "-a", "-f", "-")
	cmd.Stdin = strings.NewReader(guard)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install the guard: %v: %s", err, out)
	}

	var handles []string

	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if strings.HasPrefix(line, "add rule inet billet_guard input ") && len(fields) > 3 &&
			fields[len(fields)-3] == "#" && fields[len(fields)-2] == "handle" {
			handles = append(handles, fields[len(fields)-1])
		}
	}

	// TAKEN AWAY WHATEVER IS FOUND, registered before the count is judged: the batch is in.
	t.Cleanup(func() {
		for _, h := range handles {
			if err := run("nft", "delete", "rule", "inet", "billet_guard", "input", "handle", h); err != nil {
				t.Errorf("take away the guard's rule this test added: %v", err)
			}
		}
	})

	if len(handles) != 1 {
		t.Fatalf("nft echoed %d handles for the guard's one rule: %s", len(handles), out)
	}

	host := egress.NewHost(t.TempDir(), slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("the egress host is not ready: %v", err)
	}

	n.p = realWorkspaceProvider(t, host)

	return n, true
}

// realWorkspaceProvider is a provider on this host with a stub VMM binary, which nothing
// here runs, a workspace range and the egress host.
func realWorkspaceProvider(t *testing.T, host *egress.Host) *Provider {
	t.Helper()

	base := t.TempDir()
	bin := filepath.Join(base, "firecracker-v1.16.1")

	if err := forkSafeWriteFile(bin, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(base, "firecracker")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}

	kernel := filepath.Join(base, "vmlinux")
	if err := os.WriteFile(kernel, []byte("no kernel"), 0o644); err != nil {
		t.Fatal(err)
	}

	p, err := New(testDeployment, config.FirecrackerConfig{
		BinaryPath: link, JailerPath: filepath.Join(base, "jailer"), KernelImage: kernel,
		ChrootBase: shortDir(t), Bridge: "wsbr0", WorkspaceNetwork: "10.231.0.0/18",
	}, &fakeDisk{device: "/dev/null"}, WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return p
}

// workspace has the provider make one workspace's network, with its guest in a namespace
// of its own on a veth named as its tap, answering its tag on the preview port.
func (n *realWorkspaceNet) workspace(t *testing.T, tag, name string) *realWorkspace {
	t.Helper()

	guestNS := "ws-guest-" + n.tag + "-" + tag
	sh(t, "ip", "netns", "add", guestNS)
	t.Cleanup(func() { _ = run("ip", "netns", "del", guestNS) }) //nolint:errcheck // this run's, if it is still there

	p := n.p
	p.guestLink = func(inside func(bin string, args ...string) error, tap string, _ int) error {
		return inside("ip", "link", "add", tap, "type", "veth", "peer", "name", "eth0", "netns", guestNS)
	}

	j := p.jailFor(name)

	if err := p.claim(j); err != nil {
		t.Fatalf("claim the jail of %s: %v", name, err)
	}

	res, err := p.claimResources(t.Context(), j)
	if err != nil {
		t.Fatalf("claim the resources of %s: %v", name, err)
	}

	policy, err := egress.Compile([]string{"allowed.test", "192.168.77.0/24"})
	if err != nil {
		t.Fatal(err)
	}

	spec := provider.Spec{
		Name: name, Trust: provider.TrustTrusted, Egress: policy,
		Workspace: &provider.WorkspaceSpec{PreviewPorts: []uint16{8080}},
	}

	rec, err := p.workspaceRecordFor(res, goldenNetwork{
		Address: realWorkspaceGuest.String(), MAC: realWorkspaceGuestMAC, Gateway: realWorkspaceGateway.String(),
		GatewayMAC: "5a:91:3c:00:00:01",
	}, spec)
	if err != nil {
		t.Fatal(err)
	}

	res.Workspace = &rec

	// A FORK PROVED UNIQUE AND RELEASED, as a restore records one (#938): a preview is
	// dialled only to such a fork.
	res.Released = true
	res.Unique = &uniqueRecord{MachineID: "0123456789abcdef", HostKeys: "1123456789abcdef",
		Hostname: "2123456789abcdef", Docker: "3123456789abcdef"}

	if err := p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if err := p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("the host's rules around workspaces: %v", err)
	}

	w, err := p.makeWorkspaceNetwork(t.Context(), j, spec, res)
	if err != nil {
		t.Fatalf("make the network of %s: %v", name, err)
	}

	p.workspaces.put(name, w)

	t.Cleanup(func() {
		p.workspaces.drop(name)
		p.detachEgress(context.WithoutCancel(t.Context()), name)

		if _, err := p.removeWorkspaceLink(context.WithoutCancel(t.Context()), res.Tap, name); err != nil {
			t.Errorf("remove the veth of %s: %v", name, err)
		}
	})

	// THE GUEST, AS A FORK RESUMES: the golden's address and hardware address, its route
	// through the golden's gateway.
	sh(t, "ip", "-n", guestNS, "link", "set", "eth0", "address", realWorkspaceGuestMAC)
	sh(t, "ip", "-n", guestNS, "addr", "add", realWorkspaceGuest.String()+"/24", "dev", "eth0")
	sh(t, "ip", "-n", guestNS, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", guestNS, "link", "set", "lo", "up")
	sh(t, "ip", "-n", guestNS, "route", "add", "default", "via", realWorkspaceGateway.Addr().String())

	for _, port := range []uint16{8080, 2222} {
		listenIn(t, guestNS, netip.AddrPortFrom(realWorkspaceGuest, port), tag)
	}

	link, err := workspacenet.LinkFor(p.pool, mustTapIndex(t, res.Tap))
	if err != nil {
		t.Fatal(err)
	}

	// ITS GUEST RUNS, so it is dialled, as a launch marks it once its restore has.
	w.ready.Store(true)

	return &realWorkspace{tag: tag, name: name, guestNS: guestNS, res: res, link: link, guest: realWorkspaceGuest, net: w}
}

func mustTapIndex(t *testing.T, tap string) int {
	t.Helper()

	n, err := tapIndex(tap)
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// relay reads what a connection DialWorkspace opens to a workspace's port says.
func (n *realWorkspaceNet) relay(t *testing.T, w *realWorkspace, port uint16) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, err := n.p.DialWorkspace(ctx, w.name, port)
	if err != nil {
		t.Fatalf("DialWorkspace(%s, %d): %v", w.name, port, err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // the read below fails without it

	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read from %s's port %d: %v", w.name, port, err)
	}

	return strings.TrimSpace(string(got))
}

// relayOverChannel reads what a stream on a relay channel says, opened by the plane's side and
// accepted by the node's side through DialWorkspace, as the node runtime does.
func (n *realWorkspaceNet) relayOverChannel(t *testing.T, w *realWorkspace, port uint16) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	planeEnd, nodeEnd := net.Pipe()

	plane := mux.Open(ctx, planeEnd, mux.Options{})
	node := mux.Accept(ctx, nodeEnd, mux.Options{}, func(ctx context.Context, open []byte) (io.ReadWriteCloser, error) {
		if string(open) != w.name {
			return nil, &mux.Refusal{Code: "not_found"}
		}

		return n.p.DialWorkspace(ctx, w.name, port)
	})

	defer node.Wait()
	defer plane.Close()

	stream, err := plane.Open(ctx, []byte(w.name))
	if err != nil {
		t.Fatalf("open a relay stream to %s's port %d: %v", w.name, port, err)
	}
	defer stream.Close()

	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read a relay stream from %s's port %d: %v", w.name, port, err)
	}

	return strings.TrimSpace(string(got))
}

func (n *realWorkspaceNet) mustConnect(t *testing.T, ns string, to netip.AddrPort, what string) {
	t.Helper()

	if err := dialIn(t, ns, to); err != nil {
		t.Fatalf("control: %s (%s): %v", what, to, err)
	}
}

func (n *realWorkspaceNet) mustNotConnect(t *testing.T, ns string, to netip.AddrPort, what string) {
	t.Helper()

	if err := dialIn(t, ns, to); err == nil {
		t.Errorf("%s reached %s", what, to)
	}
}

// resolve asks the guest's gateway, from the guest, what allowed.test is.
func (n *realWorkspaceNet) resolve(t *testing.T, ns string) (netip.Addr, error) {
	t.Helper()

	var (
		addr netip.Addr
		err  error
	)

	// ONE EXCHANGE ON A SOCKET MADE HERE, never net.Resolver: it dials from goroutines of
	// its own, on threads in whatever namespace they are in (measured: the host's, which
	// reached the test's resolver directly and admitted nothing).
	inNamed(t, ns, func() {
		var conn net.Conn

		resolver := netip.AddrPortFrom(realWorkspaceGateway.Addr(), 53)

		conn, err = (&net.Dialer{}).DialContext(t.Context(), "udp4", resolver.String())
		if err != nil {
			return
		}
		defer conn.Close()

		name := dnsmessage.MustNewName("allowed.test.")

		var query []byte

		query, err = (&dnsmessage.Message{
			Header:    dnsmessage.Header{ID: 0x5151, RecursionDesired: true},
			Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
		}).Pack()
		if err != nil {
			return
		}

		_ = conn.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // the read fails without it

		if _, err = conn.Write(query); err != nil {
			return
		}

		buf := make([]byte, 1500)

		var n int

		if n, err = conn.Read(buf); err != nil {
			return
		}

		var reply dnsmessage.Message
		if err = reply.Unpack(buf[:n]); err != nil {
			return
		}

		for i := range reply.Answers {
			if a, ok := reply.Answers[i].Body.(*dnsmessage.AResource); ok {
				addr = netip.AddrFrom4(a.A)

				return
			}
		}

		err = fmt.Errorf("an answer with no address, rcode %v", reply.RCode)
	})

	return addr, err
}

// hostCounter is how many packets the host's rule refusing a new connection toward a
// workspace has counted in chain (forward or output) of its workspace table.
func hostCounter(t *testing.T, chain string) int64 {
	t.Helper()

	// THE RULE THAT MATCHES A NEW CONNECTION TOWARD A WORKSPACE AND COUNTS: the first in
	// either chain with a ct state match.
	return hostCounterOf(t, chain, func(expr string) bool { return strings.Contains(expr, "state") })
}

// internalRangesCounter is how many new connections the host's rule refusing a
// workspace's internal ranges has counted.
func internalRangesCounter(t *testing.T) int64 {
	t.Helper()

	return hostCounterOf(t, "forward", func(expr string) bool { return strings.Contains(expr, "169.254.0.0") })
}

// hostCounterOf is the packet count of the first rule in one of the host's chains whose
// expression the match accepts.
func hostCounterOf(t *testing.T, chain string, match func(expr string) bool) int64 {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "-j", "list", "chain", "inet", "billet_workspace", chain).Output()
	if err != nil {
		t.Fatalf("list the host's %s chain: %v", chain, err)
	}

	var doc struct {
		Nftables []struct {
			Rule *struct {
				Expr []map[string]any `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}

	for _, entry := range doc.Nftables {
		if entry.Rule == nil || !match(fmt.Sprint(entry.Rule.Expr)) {
			continue
		}

		for _, expr := range entry.Rule.Expr {
			if c, ok := expr["counter"].(map[string]any); ok {
				if packets, ok := c["packets"].(float64); ok {
					return int64(packets)
				}
			}
		}
	}

	t.Fatalf("the host's %s chain has no counted rule of that kind: %s", chain, out)

	return 0
}

// dialIn connects to to from a socket made in the named namespace, "" for this one.
func dialIn(t *testing.T, ns string, to netip.AddrPort) error {
	t.Helper()

	var err error

	dial := func() {
		var conn net.Conn

		conn, err = (&net.Dialer{Timeout: 2 * time.Second}).Dial("tcp4", to.String())
		if err == nil {
			_ = conn.Close()
		}
	}

	if ns == "" {
		dial()
	} else {
		inNamed(t, ns, dial)
	}

	return err
}

// dialFrom connects to to from a socket made in a workspace's namespace, as the relay
// does, but to any port: what the namespace's rule alone refuses.
func dialFrom(t *testing.T, ns netNamespace, to netip.AddrPort) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	conn, err := ns.Dial(ctx, to)
	if err == nil {
		_ = conn.Close()
	}

	return err
}

// listenInNamespace answers say to every connection on at, from a socket made inside a
// workspace's namespace, until the stop it answers is called or the test ends. The socket
// holds the namespace, so a test that waits for the namespace to go stops it first.
func listenInNamespace(t *testing.T, ns netNamespace, at netip.AddrPort, say string) (stop func()) {
	t.Helper()

	handle, ok := ns.(*workspacenet.Namespace)
	if !ok {
		t.Fatalf("the namespace is a %T, not one a socket can be made in", ns)
	}

	var l net.Listener

	if err := handle.Do(func() error {
		var err error

		l, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp4", at.String())

		return err
	}); err != nil {
		t.Fatalf("listen on %s in the workspace's namespace: %v", at, err)
	}

	stop = func() { _ = l.Close() }
	t.Cleanup(stop)

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			_, _ = conn.Write([]byte(say + "\n")) //nolint:errcheck // a client that left fails for itself
			_ = conn.Close()
		}
	}()

	return stop
}

// listenIn answers say to every connection on at, from a socket made in the named
// namespace ("" for this one), until the test ends.
func listenIn(t *testing.T, ns string, at netip.AddrPort, say string) {
	t.Helper()

	var (
		l   net.Listener
		err error
	)

	listen := func() { l, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp4", at.String()) }

	if ns == "" {
		listen()
	} else {
		inNamed(t, ns, listen)
	}

	if err != nil {
		t.Fatalf("listen on %s in %q: %v", at, ns, err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			_, _ = conn.Write([]byte(say + "\n")) //nolint:errcheck // a client that left fails for itself
			_ = conn.Close()
		}
	}()
}

// egressDenied is how many packets a guest's own egress chain has refused, by its
// counter.
func egressDenied(t *testing.T, key string) int64 {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "-j", "list", "counter", "inet", "billet_egress_routed",
		"denied_c_"+key).Output()
	if err != nil {
		t.Fatalf("list A's refusal counter: %v", err)
	}

	var doc struct {
		Nftables []struct {
			Counter *struct {
				Packets int64 `json:"packets"`
			} `json:"counter"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}

	for _, entry := range doc.Nftables {
		if entry.Counter != nil {
			return entry.Counter.Packets
		}
	}

	t.Fatalf("A has no refusal counter: %s", out)

	return 0
}

// echoIn echoes every line each connection on at sends, from a socket made in the named
// namespace, until the test ends.
func echoIn(t *testing.T, ns string, at netip.AddrPort) {
	t.Helper()

	var (
		l   net.Listener
		err error
	)

	inNamed(t, ns, func() { l, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp4", at.String()) })

	if err != nil {
		t.Fatalf("listen on %s in %q: %v", at, ns, err)
	}

	// EVERY CONNECTION IT ACCEPTED IS CLOSED AND ITS COPY JOINED WHEN THE TEST ENDS: a
	// client the rules cut off never sends the FIN that would end the copy itself.
	// One accepted as the cleanup runs is closed by the accept loop, which sees closed.
	var (
		mu       sync.Mutex
		closed   bool
		accepted []net.Conn
		copies   sync.WaitGroup
	)

	t.Cleanup(func() {
		_ = l.Close()

		mu.Lock()
		closed = true

		for _, conn := range accepted {
			_ = conn.Close()
		}
		mu.Unlock()

		copies.Wait()
	})

	copies.Add(1)

	go func() {
		defer copies.Done()

		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			if closed {
				mu.Unlock()

				_ = conn.Close()

				return
			}

			accepted = append(accepted, conn)
			mu.Unlock()

			copies.Add(1)

			go func() {
				defer copies.Done()
				defer conn.Close()

				_, _ = io.Copy(conn, conn) //nolint:errcheck // a client that left ends its copy
			}()
		}
	}()
}

// holdIn opens a connection to to from a socket made in the named namespace, and closes
// it when the test ends.
func holdIn(t *testing.T, ns string, to netip.AddrPort) net.Conn {
	t.Helper()

	var (
		conn net.Conn
		err  error
	)

	inNamed(t, ns, func() { conn, err = (&net.Dialer{Timeout: 2 * time.Second}).Dial("tcp4", to.String()) })

	if err != nil {
		t.Fatalf("control: hold a connection to %s from %q: %v", to, ns, err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// echoes reports whether a line written on conn comes back within two seconds.
func echoes(conn net.Conn, line string) bool {
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return false
	}

	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		return false
	}

	got, err := bufio.NewReader(conn).ReadString('\n')

	return err == nil && got == line+"\n"
}

// serveDNS answers allowed.test with realWorkspaceAllowed on at, and every other name
// with nothing, until the test ends.
func serveDNS(t *testing.T, at netip.AddrPort) {
	t.Helper()

	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(at))
	if err != nil {
		t.Fatalf("listen for DNS on %s: %v", at, err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		buf := make([]byte, 1500)

		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}

			var msg dnsmessage.Message
			if msg.Unpack(buf[:n]) != nil || len(msg.Questions) != 1 {
				continue
			}

			msg.Response, msg.RecursionAvailable = true, true

			if q := msg.Questions[0]; q.Name.String() == "allowed.test." && q.Type == dnsmessage.TypeA {
				msg.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: realWorkspaceAllowed.As4()},
				}}
			}

			if out, err := msg.Pack(); err == nil {
				_, _ = conn.WriteToUDPAddrPort(out, from) //nolint:errcheck // a client that left fails for itself
			}
		}
	}()
}

// renew sends the guest's DHCP renewal from the guest, unicast to its server or broadcast
// as a rebinding, and checks it is granted the golden's address.
func renew(t *testing.T, ns string, broadcast bool) error {
	t.Helper()

	var result error

	inNamed(t, ns, func() {
		lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
			var opErr error

			if err := raw.Control(func(fd uintptr) {
				if opErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); opErr == nil {
					opErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BROADCAST, 1)
				}
			}); err != nil {
				return err
			}

			return opErr
		}}

		pc, err := lc.ListenPacket(t.Context(), "udp4", netip.AddrPortFrom(realWorkspaceGuest, 68).String())
		if err != nil {
			result = err

			return
		}
		defer pc.Close()

		to := netip.AddrPortFrom(realWorkspaceGateway.Addr(), 67)
		if broadcast {
			to = netip.MustParseAddrPort("255.255.255.255:67")
		}

		mac, err := net.ParseMAC(realWorkspaceGuestMAC)
		if err != nil {
			result = err

			return
		}

		var header [236]byte

		header[0], header[1], header[2] = 1, 1, 6
		binary.BigEndian.PutUint32(header[4:8], 0x5e5e5e5e)
		copy(header[12:16], realWorkspaceGuest.AsSlice())
		copy(header[28:], mac)

		req := append(header[:], 99, 130, 83, 99, 53, 1, 3, 255)

		if _, err := pc.WriteTo(req, net.UDPAddrFromAddrPort(to)); err != nil {
			result = err

			return
		}

		_ = pc.SetReadDeadline(time.Now().Add(3 * time.Second)) //nolint:errcheck // the read fails without it

		buf := make([]byte, 1500)

		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			result = fmt.Errorf("no answer: %w", err)

			return
		}

		reply := buf[:n]

		switch {
		case n < 244 || reply[0] != 2 || binary.BigEndian.Uint32(reply[4:8]) != 0x5e5e5e5e:
			result = fmt.Errorf("an answer that is not to this request: % x", reply[:min(n, 44)])
		case !bytes.Equal(reply[16:20], realWorkspaceGuest.AsSlice()):
			result = fmt.Errorf("granted %v, want %s", reply[16:20], realWorkspaceGuest)
		case !bytes.Contains(reply[240:], []byte{53, 1, 5}):
			result = errors.New("the answer is not an ACK")
		}
	})

	return result
}

// inNamed runs fn on a thread in the named namespace, and puts the thread back after.
//
// PUT BACK, NEVER LEFT TO END LOCKED: the runtime never ends the main thread, so one left
// locked in another namespace on it stays there, and everything that names this process
// by its pid then names that namespace (measured: a veth sent to this pid landed in the
// last namespace this helper entered, when it once left its threads locked).
func inNamed(t *testing.T, name string, fn func()) {
	t.Helper()

	failed := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		home, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()

			failed <- err

			return
		}
		defer home.Close()

		ns, err := os.Open("/run/netns/" + name)
		if err != nil {
			runtime.UnlockOSThread()

			failed <- err

			return
		}
		defer ns.Close()

		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()

			failed <- err

			return
		}

		fn()

		// A THREAD THAT CANNOT GO BACK ENDS LOCKED, which is the one case left above.
		if err := unix.Setns(int(home.Fd()), unix.CLONE_NEWNET); err != nil {
			failed <- fmt.Errorf("return from %s: %w", name, err)

			return
		}

		runtime.UnlockOSThread()

		failed <- nil
	}()

	if err := <-failed; err != nil {
		t.Fatalf("enter namespace %s: %v", name, err)
	}
}

// sh runs a command the test's network needs, failing the test on an error.
func sh(t *testing.T, args ...string) {
	t.Helper()

	if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// run runs a command whose failure is an answer.
func run(args ...string) error {
	return exec.Command(args[0], args[1:]...).Run() //nolint:noctx // a short command this test composes
}
