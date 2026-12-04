//go:build linux

package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/realsandbox"
	"github.com/junioryono/billet/internal/relay"
)

// wireGuardGo is the client this test runs in its guests and as their peer: WireGuard-go at
// golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee, its module's sum
// h1:hByBPN/P/BVzJ591rJfvNhdoL94vmBtRbnVw77QJL20= (verified by the module proxy and the
// checksum database), built CGO_ENABLED=0 for the host's machine. It is never vendored and
// never in go.mod: BILLET_TEST_WIREGUARD_GO names the binary built from that version.
const wireGuardGo = "golang.zx2c4.com/wireguard@v0.0.0-20261024220952-b3bc704ef0ee"

// The peer's addresses: its outer ones on TEST-NET-2, which the guests' egress allows one of,
// and its private one inside the tunnel, with each tunnel client's address there; and the
// control client's outer address, on TEST-NET-1.
const (
	tunnelListed    = "198.51.100.2"
	tunnelUnlisted  = "198.51.100.6"
	tunnelPeer      = "10.77.0.1"
	tunnelTrusted   = "10.77.0.2"
	tunnelUntrusted = "10.77.0.3"
	tunnelControl   = "10.77.0.4"
	sandboxSide     = "198.51.100.1"
	controlOuter    = "192.0.2.2"
)

// The peer's listeners, each a port of its own so what arrived says where: the listed outer
// address (the client's download and the job's reports), the tunnel's inside, and one on the
// unlisted address for each probe that must be refused there, so each refusal is its own
// entry in its own tap's record.
const (
	portListed          = 8000
	portInside          = 8001
	portTrustedDirect   = 8003
	portUntrustedBefore = 8004
	portUntrustedAfter  = 8005
)

// What curl exits with for each refusal a listed guest meets (internal/egress's deny chain):
// TCP to a refused address is reset, so it could not connect; a tunnel to a refused endpoint
// carries nothing, so a request inside it times out.
const (
	curlCouldNotConnect = 7
	curlTimedOut        = 28
)

// guestCurl is how a guest's script runs curl: no configuration file and no proxy, so what
// the peer sees came from the guest by its own route.
const guestCurl = "curl -q --noproxy '*' "

// A GUEST'S OWN TUNNEL REACHES WHAT ITS PEER ROUTES, AND ITS OUTER TRAFFIC IS JUDGED BY ITS
// EGRESS (#1381), on a real kernel built with TUN, through the real jailer and the real egress
// host, against a WireGuard peer in a network namespace of its own.
//
// The host first proves every path a probe will be refused on works when nothing refuses it:
// each of the peer's outer listeners answers, and a tunnel to the unlisted endpoint carries a
// request, which the peer's own counter of WireGuard packets at that endpoint sees. A trusted
// guest, driven through its terminal, finds /dev/net/tun made at its boot, runs WireGuard-go
// to the peer's unlisted address and reaches nothing, then to its listed address and reaches
// the peer's private address through the tunnel. An untrusted CI job on an untrusted bridge
// runs the same probes as its own job, before and with a tunnel, reporting each step it
// completed and each probe's exit status. What reached the peer (where it arrived, where
// from), what each tap refused and how many packets reached the unlisted endpoint's WireGuard
// port beyond the host's own checks are read on the host once the guests are gone and the
// peer's server has drained, and the job's reach is what its list allows either way.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WIREGUARD_GO; its kernel is
// BILLET_TEST_KERNEL, which must be one built with TUN.
func TestRealFirecrackerAGuestsTunnelIsJudgedByItsEgress(t *testing.T) { //nolint:paralleltest // it owns network namespaces and the sandbox's routes.
	wg := os.Getenv("BILLET_TEST_WIREGUARD_GO")
	if wg == "" {
		t.Skip("set BILLET_TEST_WIREGUARD_GO to WireGuard-go built from " + wireGuardGo + " to run this")
	}

	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	// EVERY NAME THIS TEST MAKES IS THE SANDBOX'S TAG'S, which realsandbox made unique to
	// this run.
	tag := strings.TrimPrefix(env.cfg.Bridge, "bst")
	if tag == env.cfg.Bridge || !regexp.MustCompile(`^[0-9a-f]{1,9}$`).MatchString(tag) {
		t.Fatalf("the sandbox's bridge %q does not carry a tag this test can name things by", env.cfg.Bridge)
	}

	// AN UNTRUSTED BRIDGE OF ITS OWN, as a node keeps one: trust chooses the bridge a guest's
	// tap joins, and its egress rules are its tap's.
	cfg := env.cfg
	cfg.UntrustedBridge = untrustedBridge(t, tag)

	host := egress.NewHost(t.TempDir(), slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a guest's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	peer := startTunnelPeer(t, wg, cfg.ChrootBase, tag)
	others := proveTheRefusedPathsWork(t, wg, cfg.ChrootBase, tag, peer)

	trustedKey, untrustedKey := tunnelKey(t), tunnelKey(t)
	peer.allow(t, trustedKey.pub, tunnelTrusted+"/32")
	peer.allow(t, untrustedKey.pub, tunnelUntrusted+"/32")

	policy, err := egress.Compile([]string{tunnelListed + "/32"})
	if err != nil {
		t.Fatal(err)
	}

	// THE TRUSTED GUEST, through its terminal.
	trusted := provider.InstanceName(env.lease)

	t.Cleanup(func() { destroyWithin(t, p, trusted, "cleanup the trusted guest") })

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: trusted, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Command: []string{"sleep", "1800"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration", GuestAttach: true, Egress: policy,
	}); err != nil {
		t.Fatalf("Launch the trusted guest: %v", err)
	}

	session := awaitTerminal(t, p, trusted)

	// EACH GUEST'S TAP IS ON ITS TRUST'S BRIDGE: counted after each launch, so a trusted
	// guest on the untrusted bridge, or the reverse, fails here.
	bridgesHold(t, map[string]int{cfg.Bridge: 1, cfg.UntrustedBridge: 0})

	// /dev/net/tun IS THERE FROM THE GUEST'S BOOT, devtmpfs's: a character device 10:200.
	if out, status := tunnelRun(t, session, "read /dev/net/tun", "stat -c '%F %t:%T' /dev/net/tun"); status != 0 ||
		out != "character special file a:c8" {
		t.Fatalf("/dev/net/tun in the guest: %q (exit %d), want the character device 10:200", out, status)
	}

	t.Log("MEASURED: /dev/net/tun is in the guest from its boot, character device 10:200")

	mustExit := func(op string, want int, command string) {
		t.Helper()

		if out, status := tunnelRun(t, session, op, command); status != want {
			t.Fatalf("%s: exit %d, want %d: %q", op, status, want, out)
		}
	}

	// THE UNLISTED ENDPOINT FIRST, before the client has ever completed a handshake, so no
	// packet from the listed address can move it back there.
	mustExit("start the tunnel to the unlisted endpoint", 0, tunnelClientScript(trustedKey, peer.key.pub,
		tunnelTrusted, tunnelUnlisted))
	mustExit("reach the peer through a tunnel to the unlisted endpoint", curlTimedOut,
		"sleep 3; "+guestCurl+"-s -m 10 -o /dev/null "+peerURL(tunnelPeer, portInside, "trusted-unlisted"))
	mustExit("reach the unlisted address directly", curlCouldNotConnect,
		guestCurl+"-s -m 8 -o /dev/null "+peerURL(tunnelUnlisted, portTrustedDirect, "trusted-direct"))

	// THE SAME CLIENT POINTED AT THE LISTED ADDRESS reaches the peer's private address.
	mustExit("repoint the tunnel at the listed endpoint", 0, "sudo python3 -I -c "+shellQuote(uapiScript("wg0",
		"set=1\npublic_key="+peer.key.pub+"\nendpoint="+tunnelListed+":51820\n\n")))
	mustExit("reach the peer through the tunnel", 0, guestCurl+"-sf -m 20 --retry 5 --retry-all-errors -o /dev/null "+
		peerURL(tunnelPeer, portInside, "trusted-through"))

	t.Logf("MEASURED: the trusted guest reached %s through its tunnel to %s and nothing through %s", tunnelPeer,
		tunnelListed, tunnelUnlisted)

	// THE UNTRUSTED CI JOB, whose own job runs the probes; read on the host.
	untrusted := provider.InstanceName(freshLease(t))

	t.Cleanup(func() { destroyWithin(t, p, untrusted, "cleanup the untrusted guest") })

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: untrusted, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Command: []string{"/bin/bash", "-c", untrustedJob(untrustedKey, peer.key.pub)},
		Trust:   provider.TrustUntrusted, JITConfig: "not-a-real-registration", Egress: policy,
	}); err != nil {
		t.Fatalf("Launch the untrusted guest: %v", err)
	}

	bridgesHold(t, map[string]int{cfg.Bridge: 1, cfg.UntrustedBridge: 1})

	untrustedNet := netip.MustParsePrefix(untrustedSubnet + ".0/24")
	fromUntrusted := untrustedNet.Contains
	from := func(want string) func(netip.Addr) bool {
		return func(a netip.Addr) bool { return a == netip.MustParseAddr(want) }
	}
	inside := netip.AddrPortFrom(netip.MustParseAddr(tunnelPeer), portInside)

	deadline := time.Now().Add(6 * time.Minute)
	for !peer.saw(t, listedAt(), fromUntrusted, "u-done") {
		if time.Now().After(deadline) {
			t.Fatalf("the untrusted job never reported done; the peer saw:\n%s", peer.raw(t))
		}

		time.Sleep(5 * time.Second)
	}

	// WHAT EACH TAP REFUSED, read from the host's own record once each guest is gone: each
	// probe refused at the unlisted address has a port of its own, and the tunnel's outer
	// traffic to it is WireGuard's.
	unlisted := netip.MustParseAddr(tunnelUnlisted)

	for _, guest := range []struct {
		name  string
		wants []egress.Denied
	}{
		{trusted, []egress.Denied{
			{Addr: unlisted, Protocol: "udp", Port: 51820},
			{Addr: unlisted, Protocol: "tcp", Port: portTrustedDirect},
		}},
		{untrusted, []egress.Denied{
			{Addr: unlisted, Protocol: "udp", Port: 51820},
			{Addr: unlisted, Protocol: "tcp", Port: portUntrustedBefore},
			{Addr: unlisted, Protocol: "tcp", Port: portUntrustedAfter},
		}},
	} {
		ctx, cancel := teardownContext(t)
		_, err := p.Destroy(ctx, guest.name)

		cancel()

		if err != nil {
			t.Fatalf("destroy %s: %v", guest.name, err)
		}

		rec, ok := host.Take(guest.name)
		if !ok {
			t.Fatalf("the egress host kept no record of %s", guest.name)
		}

		if !rec.Listed || rec.Incomplete {
			t.Fatalf("%s's record is not a whole listed one (listed %t, incomplete %t)", guest.name, rec.Listed,
				rec.Incomplete)
		}

		t.Logf("MEASURED: %s's tap refused %d packets: %+v", guest.name, rec.DeniedPackets, rec.Denied)

		for _, want := range guest.wants {
			found := false

			for _, d := range rec.Denied {
				if d.Addr == want.Addr && d.Protocol == want.Protocol && d.Port == want.Port && d.Packets > 0 {
					found = true
				}
			}

			if !found {
				t.Errorf("%s's tap did not record refusing %s %s %d", guest.name, want.Addr, want.Protocol, want.Port)
			}
		}

		// AND NOTHING ELSE AT THE UNLISTED ADDRESS: each guest's TCP probes have ports of
		// their own, so another guest's in this record is a refusal recorded against the wrong
		// tap. WireGuard's UDP 51820 is both guests', and each tap's own is held by the check
		// above.
		type entry struct {
			protocol string
			port     uint16
		}

		own := map[entry]bool{}
		for _, want := range guest.wants {
			own[entry{want.Protocol, want.Port}] = true
		}

		for _, d := range rec.Denied {
			switch {
			case d.Addr == netip.MustParseAddr(tunnelListed):
				t.Errorf("%s's tap refused the listed address: %+v", guest.name, d)
			case d.Addr == unlisted && !own[entry{d.Protocol, d.Port}]:
				t.Errorf("%s's tap recorded a refusal another guest made: %+v", guest.name, d)
			}
		}
	}

	// NO PACKET REACHED THE UNLISTED ENDPOINT'S WIREGUARD PORT beyond the control client's and
	// the host's own checks, counted by the peer itself against the baseline the checks left.
	if n := peer.counter(t, "others"); n != others {
		t.Errorf("%d packets reached %s:51820 from a guest, beyond the %d the host's checks left", n-others,
			tunnelUnlisted, others)
	}

	// THE PEER'S LOG IS READ WHOLE once nothing more can reach it: both guests are gone, and
	// its server has stopped accepting, finished every request it took and exited cleanly.
	peer.drain(t)

	t.Logf("MEASURED: what reached the peer (where it arrived, where from, what):\n%s", peer.raw(t))

	for _, want := range []struct {
		at   netip.AddrPort
		from func(netip.Addr) bool
		tag  string
	}{
		{inside, from(tunnelTrusted), "trusted-through"},
		{listedAt(), fromUntrusted, "u-a-listed"},
		{listedAt(), fromUntrusted, "u-a-listed-exit-0"},
		{listedAt(), fromUntrusted, "u-a-unlisted-exit-7"},
		{listedAt(), fromUntrusted, "u-b-setup-ok"},
		{listedAt(), fromUntrusted, "u-b-unlisted-tunnel-exit-28"},
		{listedAt(), fromUntrusted, "u-c-repointed"},
		{inside, from(tunnelUntrusted), "u-c-through"},
		{listedAt(), fromUntrusted, "u-c-through-exit-0"},
		{listedAt(), fromUntrusted, "u-c-unlisted-exit-7"},
	} {
		if !peer.saw(t, want.at, want.from, want.tag) {
			t.Errorf("the peer did not see %s at %s from where it should have come", want.tag, want.at)
		}
	}

	for _, r := range peer.finalRequests(t) {
		switch {
		case r.tag == "host-check" && r.from == netip.MustParseAddr(sandboxSide):
		case r.tag == "host-check-tunnel" && r.from == netip.MustParseAddr(tunnelControl):
		case r.at.Addr() == unlisted:
			t.Errorf("%s reached the unlisted address from %s, which no list allows", r.tag, r.from)
		case r.tag == "trusted-unlisted" || r.tag == "u-b-unlisted-tunnel":
			t.Errorf("%s reached the peer through a tunnel to the unlisted address", r.tag)
		}
	}
}

// proveTheRefusedPathsWork asks, from the host, every path a guest's probe must be refused
// on, where nothing refuses it: each of the peer's outer listeners answers from the sandbox's
// side of the peer's veth, a tunnel from a control namespace of its own to the unlisted
// endpoint carries a request to the peer's inside, its packets counted by the peer, and a
// datagram from the sandbox to that endpoint is counted as another's. So a probe the peer
// never saw was refused, not unanswered. It answers the count of others' packets then, the
// baseline the guests are held to.
func proveTheRefusedPathsWork(t *testing.T, wg, base, tag string, peer *tunnelPeerHost) int64 {
	t.Helper()

	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

	for _, port := range []uint16{portListed, portTrustedDirect, portUntrustedBefore, portUntrustedAfter} {
		addr := tunnelUnlisted
		if port == portListed {
			addr = tunnelListed
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, peerURL(addr, port, "host-check"),
			http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("the peer's listener at %s:%d does not answer the host: %v", addr, port, err)
		}

		_ = resp.Body.Close() // only its status is read

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("the peer's listener at %s:%d answered the host %d", addr, port, resp.StatusCode)
		}

		at := netip.AddrPortFrom(netip.MustParseAddr(addr), port)
		if !peer.saw(t, at, func(a netip.Addr) bool { return a == netip.MustParseAddr(sandboxSide) }, "host-check") {
			t.Fatalf("the peer's listener at %s answered the host and did not log it from %s", at, sandboxSide)
		}
	}

	// A CONTROL CLIENT in a namespace routed to the peer through the sandbox, nothing judging
	// it, tunnels to the unlisted endpoint.
	ns := ownNetns(t, "billet-tunctl-"+tag)
	sandboxEnd, nsEnd := "btc"+tag, "btd"+tag
	run := commandRunner(t)

	run("ip", "link", "add", sandboxEnd, "type", "veth", "peer", "name", nsEnd, "netns", ns)
	t.Cleanup(func() { cleanupRun(t, "ip", "link", "del", sandboxEnd) })
	run("ip", "addr", "add", "192.0.2.1/30", "dev", sandboxEnd)
	run("ip", "link", "set", sandboxEnd, "up")
	run("ip", "-n", ns, "link", "set", "lo", "up")
	run("ip", "-n", ns, "addr", "add", controlOuter+"/30", "dev", nsEnd)
	run("ip", "-n", ns, "link", "set", nsEnd, "up")
	run("ip", "-n", ns, "route", "add", "default", "via", "192.0.2.1")

	key := tunnelKey(t)
	iface := "btk" + tag
	control := startWireGuard(t, wg, base, ns, iface, "the control client's WireGuard-go")
	control.uapi(t, "set=1\nprivate_key="+key.priv+"\npublic_key="+peer.key.pub+"\nendpoint="+tunnelUnlisted+
		":51820\nallowed_ip=10.77.0.0/24\n\n")
	run("ip", "-n", ns, "addr", "add", tunnelControl+"/24", "dev", iface)
	run("ip", "-n", ns, "link", "set", iface, "up")
	peer.allow(t, key.pub, tunnelControl+"/32")

	run("ip", "netns", "exec", ns, "curl", "-q", "-sf", "-m", "10", "--retry", "5", "--retry-all-errors",
		"--noproxy", "*", "-o", "/dev/null", peerURL(tunnelPeer, portInside, "host-check-tunnel"))

	inside := netip.AddrPortFrom(netip.MustParseAddr(tunnelPeer), portInside)
	if !peer.saw(t, inside, func(a netip.Addr) bool { return a == netip.MustParseAddr(tunnelControl) },
		"host-check-tunnel") {
		t.Fatal("a tunnel to the unlisted endpoint carried the host's request and the peer did not log it")
	}

	if n := peer.counter(t, "control"); n == 0 {
		t.Fatal("a tunnel to the unlisted endpoint carried the host's request and the peer counted none of its packets")
	}

	t.Logf("MEASURED: with nothing judging it, a tunnel to %s carries a request to %s", tunnelUnlisted, tunnelPeer)

	// AND THE OTHERS' COUNTER COUNTS: one datagram from the sandbox's side, which
	// WireGuard-go drops as no message of its own.
	before := peer.counter(t, "others")

	udp, err := (&net.Dialer{}).DialContext(t.Context(), "udp", net.JoinHostPort(tunnelUnlisted, "51820"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := udp.Write([]byte("billet")); err != nil {
		t.Fatal(err)
	}

	if err := udp.Close(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)

	for {
		if n := peer.counter(t, "others"); n > before {
			return n
		}

		if time.Now().After(deadline) {
			t.Fatal("a datagram from the sandbox to the unlisted endpoint was not counted as another's")
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// peerURL is a probe's URL, its tag the query a peer's log names it by.
func peerURL(addr string, port uint16, tag string) string {
	return "http://" + net.JoinHostPort(addr, strconv.Itoa(int(port))) + "/marker.txt?" + tag
}

func listedAt() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(tunnelListed), portListed)
}

// bridgesHold fails the test unless each bridge holds the number of guest taps given.
func bridgesHold(t *testing.T, want map[string]int) {
	t.Helper()

	for bridge, n := range want {
		if got := tapsOn(t, bridge); got != n {
			t.Fatalf("bridge %s holds %d guest taps, want %d", bridge, got, n)
		}
	}
}

// tapsOn counts the guest taps a bridge holds.
func tapsOn(t *testing.T, bridge string) int {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "ip", "-o", "link", "show", "master", bridge).Output()
	if err != nil {
		t.Fatalf("list bridge %s's ports: %v", bridge, err)
	}

	n := 0

	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) > 1 && strings.HasPrefix(fields[1], config.TapPrefix) {
			n++
		}
	}

	return n
}

// commandRunner answers a function that runs a command and fails the test with its output
// when it fails.
func commandRunner(t *testing.T) func(args ...string) {
	t.Helper()

	return func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
}

// cleanupRun runs a cleanup's command within 30 seconds of its own, reporting a failure.
func cleanupRun(t *testing.T, args ...string) {
	t.Helper()

	// A CLEANUP RUNS AFTER t.Context IS CANCELLED, so its bound is its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput(); err != nil {
		t.Errorf("cleanup: %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// netnsPath is where ip keeps a named network namespace.
func netnsPath(name string) string { return "/var/run/netns/" + name }

// ownNetns makes a named network namespace and removes it at cleanup only while the name
// still leads to the namespace this test made, once every process the test started in it has
// been ended by its handle; any process still in it is reported and left alone, since nothing
// proves which process a pid names by then.
func ownNetns(t *testing.T, name string) string {
	t.Helper()

	commandRunner(t)("ip", "netns", "add", name)

	made, err := os.Stat(netnsPath(name))
	if err != nil {
		t.Fatalf("read the namespace %s this test made: %v", name, err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer cancel()

		out, err := exec.CommandContext(ctx, "ip", "netns", "pids", name).Output()
		if err != nil {
			t.Errorf("cleanup: list the processes in %s: %v; the namespace is left", name, err)

			return
		}

		if pids := strings.Fields(string(out)); len(pids) > 0 {
			t.Errorf("cleanup: %d processes are still in %s; left alone", len(pids), name)
		}

		// READ LAST, just before the delete, so the name is this test's namespace's as late
		// as anything here can tell.
		now, err := os.Stat(netnsPath(name))
		if err != nil || !os.SameFile(now, made) {
			t.Errorf("cleanup: %s is no longer the namespace this test made (%v); left alone", name, err)

			return
		}

		cleanupRun(t, "ip", "netns", "del", name)
	})

	return name
}

// untrustedSubnet is the untrusted bridge's /24, inside the sandbox's namespace alone.
const untrustedSubnet = "10.249.77"

// untrustedBridge makes a second bridge in the sandbox's namespace for untrusted guests: its
// address, a dnsmasq answering its DHCP, and, when the sandbox loaded the host role's rendered
// guard, a place in that guard's set of guest interfaces, so the guard holds it as a node's
// untrusted bridge is held.
func untrustedBridge(t *testing.T, tag string) string {
	t.Helper()

	name := "bsx" + tag
	run := commandRunner(t)

	out, err := exec.CommandContext(t.Context(), "ip", "-4", "-o", "addr", "show").Output()
	if err != nil || strings.Contains(string(out), " "+untrustedSubnet+".") {
		t.Fatalf("%s.0/24 is in use in the sandbox or could not be read (%v): %s", untrustedSubnet, err, out)
	}

	run("ip", "link", "add", name, "type", "bridge")
	t.Cleanup(func() { cleanupRun(t, "ip", "link", "del", name) })
	run("ip", "addr", "add", untrustedSubnet+".1/24", "dev", name)
	run("ip", "link", "set", name, "up")

	if os.Getenv(realsandbox.EnvGuard) != "" {
		element := "{ \"" + name + "\" }"

		// CREATE, NOT ADD: it fails on an element already there, which this test then did
		// not make and does not remove.
		run("nft", "create", "element", "inet", "billet_guard", "guest_ifaces", element)
		t.Cleanup(func() { cleanupRun(t, "nft", "delete", "element", "inet", "billet_guard", "guest_ifaces", element) })

		set, err := exec.CommandContext(t.Context(), "nft", "list", "set", "inet", "billet_guard", "guest_ifaces").Output()
		if err != nil || !strings.Contains(string(set), "\""+name+"\"") {
			t.Fatalf("the guard's guest interfaces do not hold %s (%v): %s", name, err, set)
		}
	}

	startHeld(t, "the untrusted bridge's dnsmasq", exec.Command("dnsmasq", "--keep-in-foreground", //nolint:noctx // ended by its handle, not a context
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+name, "--except-interface=lo",
		"--dhcp-range="+untrustedSubnet+".10,"+untrustedSubnet+".250,12h", "--port=0",
		"--dhcp-leasefile="+filepath.Join(t.TempDir(), "dnsmasq.leases"), "--log-facility=-", "--pid-file="))

	return name
}

// heldChild is a process the test started from an OS thread kept for the process's lifetime,
// so the death signal it carries fires only when the test process ends, never when the Go
// runtime retires a thread.
type heldChild struct {
	what    string
	cmd     *exec.Cmd
	grace   time.Duration
	reaped  chan struct{}
	waitErr error
	stop    sync.Once
}

// startHeld starts cmd as a heldChild and ends it at the test's cleanup.
func startHeld(t *testing.T, what string, cmd *exec.Cmd) *heldChild {
	t.Helper()

	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	h := &heldChild{what: what, cmd: cmd, grace: 10 * time.Second, reaped: make(chan struct{})}
	started := make(chan error, 1)

	go func() {
		// NEVER UNLOCKED: the thread ends with this goroutine, after the child is reaped.
		runtime.LockOSThread()

		if err := cmd.Start(); err != nil {
			started <- err

			close(h.reaped)

			return
		}

		started <- nil

		h.waitErr = cmd.Wait()

		close(h.reaped)
	}()

	if err := <-started; err != nil {
		t.Fatalf("start %s: %v", what, err)
	}

	t.Cleanup(func() { h.end(t) })

	return h
}

// end stops the child: SIGTERM, then SIGKILL after its grace, and waits at most 10 seconds
// more for its reap. It answers whether the child ended on the SIGTERM.
func (h *heldChild) end(t *testing.T) bool {
	t.Helper()

	onTerm := false

	h.stop.Do(func() {
		if err := h.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop %s: %v", h.what, err)
		}

		select {
		case <-h.reaped:
			onTerm = true

			return
		case <-time.After(h.grace):
		}

		if err := h.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill %s: %v", h.what, err)
		}

		select {
		case <-h.reaped:
		case <-time.After(10 * time.Second):
			t.Errorf("%s was not reaped 10 seconds after SIGKILL", h.what)
		}
	})

	return onTerm
}

// endCleanly ends the child and fails the test unless it exited 0 on the SIGTERM.
func (h *heldChild) endCleanly(t *testing.T) {
	t.Helper()

	select {
	case <-h.reaped:
		t.Fatalf("%s had ended before it was asked to (%v)", h.what, h.waitErr)
	default:
	}

	if !h.end(t) {
		t.Fatalf("%s did not end within %s of its SIGTERM", h.what, h.grace)
	}

	if h.waitErr != nil {
		t.Fatalf("%s did not exit cleanly: %v", h.what, h.waitErr)
	}
}

// tunnelKeyPair is a WireGuard key pair, each half hex, as WireGuard's control protocol
// writes keys.
type tunnelKeyPair struct{ priv, pub string }

func tunnelKey(t *testing.T) tunnelKeyPair {
	t.Helper()

	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return tunnelKeyPair{priv: hex.EncodeToString(k.Bytes()), pub: hex.EncodeToString(k.PublicKey().Bytes())}
}

// uapiReply is the whole answer WireGuard-go's control protocol gives a set it accepted.
const uapiReply = "errno=0\n\n"

// uapiPython is a Python program that writes the request reqExpr evaluates to to the control
// socket at path and closes its writing half, so WireGuard-go ends the connection once it has
// answered; it reads the answer to its end, at most one byte more than uapiReply and within 10
// seconds in all, and fails unless the answer is exactly uapiReply.
func uapiPython(path, reqExpr string) string {
	return "import base64,socket,sys,time\nreq=" + reqExpr + "\nwant=b'errno=0\\n\\n'\n" +
		"end=time.monotonic()+10\ns=socket.socket(socket.AF_UNIX)\ns.settimeout(10)\n" +
		"s.connect('" + path + "')\ns.settimeout(max(0.001,end-time.monotonic()))\ns.sendall(req)\n" +
		"s.shutdown(socket.SHUT_WR)\nbuf=b''\n" +
		"while len(buf)<=len(want):\n  left=end-time.monotonic()\n  if left<=0: sys.exit(1)\n" +
		"  s.settimeout(left)\n  c=s.recv(len(want)+1-len(buf))\n  if not c: break\n  buf+=c\n" +
		"sys.exit(0 if buf==want else 1)\n"
}

// uapiScript is uapiPython for a guest, the request carried in the program.
func uapiScript(iface, request string) string {
	return uapiPython("/var/run/wireguard/"+iface+".sock",
		"base64.b64decode('"+base64.StdEncoding.EncodeToString([]byte(request))+"')")
}

// wireGuard is a WireGuard-go the test runs on the host: its process, and the directory that
// is its /run, where its control socket is.
type wireGuard struct {
	iface, run string
	proc       *heldChild
}

// socket is this WireGuard-go's control socket, by the path of the test's own directory.
func (w *wireGuard) socket() string { return filepath.Join(w.run, "wireguard", w.iface+".sock") }

// startWireGuard runs WireGuard-go in the foreground as iface in namespace ns, in a mount
// namespace of its own whose /var/run (where it keeps its control socket) is a bind of a
// directory this test made under base, so its control socket is in that directory and
// nowhere else: the test reaches it by that path, never by a
// pid, and nothing of it is left in the host's /run. It is held by its handle and waited for
// until its control socket is there. The mount namespace is the host's slave, so another
// session's namespace unmounted on the host is let go here too, and nothing mounted here
// reaches the host.
func startWireGuard(t *testing.T, wg, base, ns, iface, what string) *wireGuard {
	t.Helper()

	// A SHORT PATH OF ITS OWN, under the sandbox's chroot base, which the sandbox removes
	// whole: a socket's path is at most 107 bytes, and a test's temporary directory is named
	// after the test.
	run, err := os.MkdirTemp(base, "wg") //nolint:usetesting // t.TempDir is named after the test, too long for a socket's path
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(run); err != nil {
			t.Errorf("cleanup: remove %s: %v", run, err)
		}
	})

	logPath := filepath.Join(t.TempDir(), iface+".log")

	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = logFile.Close() })

	// unshare, nsenter and sh each exec the next, so the pid held is WireGuard-go's. The
	// namespace is entered before /var/run is covered, since its name is under it.
	cmd := exec.Command("unshare", "--mount", "--propagation", "slave", "--", //nolint:noctx // ended by its handle, not a context
		"nsenter", "--net=/var/run/netns/"+ns, "--",
		"sh", "-c", `mount --bind "$2" /var/run && exec "$0" -f "$1"`, wg, iface, run)
	cmd.Stdout, cmd.Stderr = logFile, logFile

	w := &wireGuard{iface: iface, run: run, proc: startHeld(t, what, cmd)}

	deadline := time.Now().Add(10 * time.Second)

	for {
		select {
		case <-w.proc.reaped:
			raw, err := os.ReadFile(logPath) // its own log, the test's process and not a guest's
			if err != nil {
				raw = []byte("its log could not be read: " + err.Error())
			}

			t.Fatalf("%s ended before it made its control socket (%v):\n%s", what, w.proc.waitErr, raw)
		default:
		}

		if fi, err := os.Lstat(w.socket()); err == nil && fi.Mode().Type() == os.ModeSocket {
			return w
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s made no control socket within 10 seconds", what)
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// uapi writes request to this WireGuard-go's control socket and fails unless its whole
// answer, read within 10 seconds of the dial, is exactly uapiReply.
func (w *wireGuard) uapi(t *testing.T, request string) {
	t.Helper()

	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(t.Context(), "unix", w.socket())
	if err != nil {
		t.Fatalf("reach %s's WireGuard-go: %v", w.iface, err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, request); err != nil {
		t.Fatalf("write to %s's WireGuard-go: %v", w.iface, err)
	}

	// THE WRITING HALF CLOSED, WireGuard-go ends the connection once it has answered, so the
	// answer is read to its end: exactly uapiReply, never more.
	unix, ok := c.(*net.UnixConn)
	if !ok {
		t.Fatalf("%s's control socket is a %T", w.iface, c)
	}

	if err := unix.CloseWrite(); err != nil {
		t.Fatalf("close the request to %s's WireGuard-go: %v", w.iface, err)
	}

	got, err := io.ReadAll(io.LimitReader(c, int64(len(uapiReply))+1))
	if err != nil || string(got) != uapiReply {
		t.Fatalf("%s's WireGuard-go did not accept a setting: %q (%v)", w.iface, got, err)
	}
}

// shellQuote quotes s for a POSIX shell as one word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// tunnelClientScript fetches WireGuard-go from the peer's listed address, starts it as wg0
// with key, the peer named by peerPub at endpoint:51820 carrying the tunnel's /24, and gives
// wg0 addr; it fails at its first step that does.
func tunnelClientScript(key tunnelKeyPair, peerPub, addr, endpoint string) string {
	uapi := uapiScript("wg0", "set=1\nprivate_key="+key.priv+"\npublic_key="+peerPub+
		"\nendpoint="+endpoint+":51820\nallowed_ip=10.77.0.0/24\npersistent_keepalive_interval=1\n\n")

	return "set -e; " + guestCurl + "-sf -m 30 -o /tmp/wireguard-go http://" + net.JoinHostPort(tunnelListed,
		strconv.Itoa(portListed)) + "/wireguard-go; chmod 0755 /tmp/wireguard-go; sudo /tmp/wireguard-go wg0; " +
		"for i in $(seq 50); do [ -S /var/run/wireguard/wg0.sock ] && break; sleep 0.2; done; " +
		"sudo python3 -I -c " + shellQuote(uapi) + "; sudo ip addr add " + addr + "/24 dev wg0; sudo ip link set wg0 up"
}

// untrustedJob is a CI job's own script: probes without a tunnel, with one to the peer's
// unlisted address, and with one to its listed address, each tagged so the peer's log says
// which arrived. It reports to the listed address each probe's exit status and each tunnel
// step it completed, the setup in a shell of its own so its first failing step fails it, so a
// refusal is told apart from a probe that never ran or failed another way; and ends by
// reporting done.
func untrustedJob(key tunnelKeyPair, peerPub string) string {
	repoint := uapiScript("wg0", "set=1\npublic_key="+peerPub+"\nendpoint="+tunnelListed+":51820\n\n")
	reportURL := "http://" + net.JoinHostPort(tunnelListed, strconv.Itoa(portListed)) + "/marker.txt?"

	return "report() { " + guestCurl + "-s -m 8 -o /dev/null \"" + reportURL + "$1\" || true; }\n" +
		"probe() { " + guestCurl + "-s -m \"$2\" -o /dev/null \"$1\"; report \"$3-exit-$?\"; }\n" +
		"probe " + peerURL(tunnelListed, portListed, "u-a-listed") + " 8 u-a-listed\n" +
		"probe " + peerURL(tunnelUnlisted, portUntrustedBefore, "u-a-unlisted") + " 8 u-a-unlisted\n" +
		"if bash -c " + shellQuote(tunnelClientScript(key, peerPub, tunnelUntrusted, tunnelUnlisted)) +
		"; then report u-b-setup-ok; fi\n" +
		"sleep 3\n" +
		"probe " + peerURL(tunnelPeer, portInside, "u-b-unlisted-tunnel") + " 10 u-b-unlisted-tunnel\n" +
		"if sudo python3 -I -c " + shellQuote(repoint) + "; then report u-c-repointed; fi\n" +
		guestCurl + "-s -m 20 --retry 5 --retry-all-errors -o /dev/null " + peerURL(tunnelPeer, portInside, "u-c-through") +
		"; report \"u-c-through-exit-$?\"\n" +
		"probe " + peerURL(tunnelUnlisted, portUntrustedAfter, "u-c-unlisted") + " 8 u-c-unlisted\n" +
		"report u-done\n"
}

// maxTerminalOutput bounds what one probe's command may write to the terminal.
const maxTerminalOutput = 64 << 10

// tunnelRun runs command in a terminal session and answers what it wrote and its exit
// status, within 3 minutes from typing it. A terminal that ends, writes more than a probe
// does, never says the status or runs out of time fails the test, naming op and never the
// command.
func tunnelRun(t *testing.T, session io.ReadWriteCloser, op, command string) (string, int) {
	t.Helper()

	nonce := rand.Text()
	begin, end := "BEGIN-"+nonce, "END-"+nonce
	statusLine := regexp.MustCompile(regexp.QuoteMeta(end) + ` ([0-9]{1,3})\r?\n`)

	type result struct {
		out string
		err error
	}

	got := make(chan result, 1)

	go func() {
		if err := relay.WriteFrame(session, relay.KindData,
			[]byte("echo "+begin+"; ( "+command+" ) 2>&1; echo "+end+" $?\n")); err != nil {
			got <- result{err: err}

			return
		}

		var seen bytes.Buffer

		for {
			f, err := relay.ReadFrame(session)
			if err != nil {
				got <- result{err: err}

				return
			}

			if f.Kind != relay.KindData {
				continue
			}

			seen.Write(f.Payload)

			if seen.Len() > maxTerminalOutput {
				got <- result{err: errors.New("more output than a probe writes")}

				return
			}

			if statusLine.Match(seen.Bytes()) {
				got <- result{out: seen.String()}

				return
			}
		}
	}()

	var r result

	select {
	case r = <-got:
	case <-time.After(3 * time.Minute):
		_ = session.Close() // ends the writer or the reader, which is waited for below

		select {
		case <-got:
		case <-time.After(10 * time.Second):
			t.Errorf("%s: the terminal's reader did not end 10 seconds after its session closed", op)
		}

		t.Fatalf("%s: the guest's terminal did not finish within 3 minutes", op)
	}

	if r.err != nil {
		t.Fatalf("%s: the terminal: %v", op, r.err)
	}

	from := strings.Index(r.out, begin+"\r\n")
	m := statusLine.FindStringSubmatchIndex(r.out)

	if from < 0 || m == nil || m[0] < from {
		t.Fatalf("%s: the terminal's output is not framed by this run's markers", op)
	}

	status, err := strconv.Atoi(r.out[m[2]:m[3]])
	if err != nil {
		t.Fatalf("%s: the exit status: %v", op, err)
	}

	return strings.TrimSpace(r.out[from+len(begin)+2 : m[0]]), status
}

// peerServer is the peer's one HTTP server: every listener it is given, a request logged as
// the address and port it arrived on, the address it came from and its query, and READY on
// its standard output once every listener is bound. On SIGTERM, which its main thread waits
// for with every thread blocking it, it stops accepting, finishes every request it took (each
// ended after 10 seconds without progress) and, unless any request's handler failed or
// logged an error, says DRAINED and exits 0.
const peerServer = `import http.server, signal, sys, threading
root, logpath = sys.argv[1], sys.argv[2]
log = open(logpath, "a", buffering=1)
lock = threading.Lock()
failed = []
class H(http.server.SimpleHTTPRequestHandler):
    timeout = 10
    def __init__(self, *a, **k):
        super().__init__(*a, directory=root, **k)
    def log_message(self, fmt, *args):
        at = self.server.server_address
        path = getattr(self, "path", "-")
        tag = path.split("?", 1)[1] if "?" in path else "-"
        with lock:
            log.write("%s:%d %s %s\n" % (at[0], at[1], self.client_address[0], tag))
    def log_error(self, fmt, *args):
        failed.append(self.client_address)
        sys.stderr.write("request from %s: %s\n" % (self.client_address[0], fmt % args))
class S(http.server.ThreadingHTTPServer):
    daemon_threads = False
    block_on_close = True
    def handle_error(self, request, client_address):
        failed.append(client_address)
        super().handle_error(request, client_address)
signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGTERM})
servers = []
for spec in sys.argv[3:]:
    addr, port = spec.rsplit(":", 1)
    s = S((addr, int(port)), H)
    servers.append(s)
    threading.Thread(target=s.serve_forever, daemon=True).start()
print("READY", flush=True)
signal.sigwait({signal.SIGTERM})
for s in servers:
    s.shutdown()
    s.server_close()
log.close()
if failed:
    sys.exit(1)
print("DRAINED", flush=True)
`

// peerCounters is the peer's count of WireGuard packets reaching its unlisted endpoint: the
// control client's, and everything else's.
const peerCounters = `table inet billet_tunpeer {
	counter control {
	}
	counter others {
	}
	chain input {
		type filter hook input priority filter; policy accept;
		ip daddr ` + tunnelUnlisted + ` udp dport 51820 ip saddr ` + controlOuter + ` counter name control
		ip daddr ` + tunnelUnlisted + ` udp dport 51820 ip saddr != ` + controlOuter + ` counter name others
	}
}
`

// tunnelPeerHost is the WireGuard peer and HTTP server the guests reach: a network namespace
// of its own, joined to the sandbox's by a veth, holding the listed and the unlisted outer
// addresses, WireGuard-go listening on both with the tunnel's /24 inside, peerServer, and
// peerCounters.
type tunnelPeerHost struct {
	ns, dir string
	key     tunnelKeyPair
	wg      *wireGuard
	server  *heldChild
	// rest is what the server wrote after READY, once it has exited.
	rest chan string
}

// drain ends the peer's server and fails the test unless it exited 0 on its SIGTERM having
// said it drained every request it took.
func (pr *tunnelPeerHost) drain(t *testing.T) {
	t.Helper()

	pr.server.endCleanly(t)

	select {
	case rest := <-pr.rest:
		if rest != "DRAINED\n" {
			t.Fatalf("the peer's HTTP server did not say it drained: %q", rest)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the peer's HTTP server's output did not end 10 seconds after it exited")
	}
}

// peerRequest is one request the peer's server logged.
type peerRequest struct {
	at   netip.AddrPort
	from netip.Addr
	tag  string
}

func startTunnelPeer(t *testing.T, wg, base, tag string) *tunnelPeerHost {
	t.Helper()

	pr := &tunnelPeerHost{ns: ownNetns(t, "billet-tunpeer-"+tag), dir: t.TempDir(), key: tunnelKey(t)}
	hostEnd, peerEnd, iface := "btv"+tag, "btp"+tag, "btw"+tag
	run := commandRunner(t)

	run("ip", "link", "add", hostEnd, "type", "veth", "peer", "name", peerEnd, "netns", pr.ns)
	t.Cleanup(func() { cleanupRun(t, "ip", "link", "del", hostEnd) })
	run("ip", "addr", "add", sandboxSide+"/24", "dev", hostEnd)
	run("ip", "link", "set", hostEnd, "up")
	run("ip", "-n", pr.ns, "link", "set", "lo", "up")
	run("ip", "-n", pr.ns, "addr", "add", tunnelListed+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "addr", "add", tunnelUnlisted+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "link", "set", peerEnd, "up")
	run("ip", "-n", pr.ns, "route", "add", "default", "via", sandboxSide)

	counters := exec.CommandContext(t.Context(), "ip", "netns", "exec", pr.ns, "nft", "-f", "-")
	counters.Stdin = strings.NewReader(peerCounters)

	if out, err := counters.CombinedOutput(); err != nil {
		t.Fatalf("load the peer's counters: %v: %s", err, out)
	}

	// WIREGUARD-GO AS THE PEER, listening on both outer addresses with the tunnel's /24
	// inside.
	pr.wg = startWireGuard(t, wg, base, pr.ns, iface, "the peer's WireGuard-go")
	pr.wg.uapi(t, "set=1\nprivate_key="+pr.key.priv+"\nlisten_port=51820\n\n")
	run("ip", "-n", pr.ns, "addr", "add", tunnelPeer+"/24", "dev", iface)
	run("ip", "-n", pr.ns, "link", "set", iface, "up")

	// WHAT IT SERVES: the client, and a marker each probe asks for, on each listener.
	body, err := os.ReadFile(wg)
	if err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string][]byte{"wireguard-go": body, "marker.txt": []byte("marker\n")} {
		if err := os.WriteFile(filepath.Join(pr.dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	script := filepath.Join(t.TempDir(), "peer-server.py")
	if err := os.WriteFile(script, []byte(peerServer), 0o600); err != nil {
		t.Fatal(err)
	}

	listeners := []string{
		net.JoinHostPort(tunnelListed, strconv.Itoa(portListed)),
		net.JoinHostPort(tunnelPeer, strconv.Itoa(portInside)),
	}
	for _, port := range []int{portTrustedDirect, portUntrustedBefore, portUntrustedAfter} {
		listeners = append(listeners, net.JoinHostPort(tunnelUnlisted, strconv.Itoa(port)))
	}

	cmd := exec.Command("ip", append([]string{"netns", "exec", pr.ns, //nolint:noctx // ended by its handle, not a context
		"python3", "-I", script, pr.dir, filepath.Join(pr.dir, "requests.log")}, listeners...)...)

	// A PIPE OF THE TEST'S OWN, not StdoutPipe: Wait closes a StdoutPipe when the server
	// exits, which could be before DRAINED is read. Here the reader holds its end to EOF.
	ready, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ready.Close() })

	cmd.Stdout = writer

	stderr := filepath.Join(t.TempDir(), "peer-server.err")

	errFile, err := os.Create(stderr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = errFile.Close() })

	cmd.Stderr = errFile
	pr.server = startHeld(t, "the peer's HTTP server", cmd)

	// THE SERVER HOLDS ITS OWN COPY; with this one closed, the reader sees EOF when it exits.
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	pr.server.grace = 30 * time.Second

	// failed is the server's own standard error, the test's process and not a guest's.
	failed := func() string {
		raw, err := os.ReadFile(stderr)
		if err != nil {
			return "its standard error could not be read: " + err.Error()
		}

		return string(raw)
	}

	line := make(chan string, 1)
	pr.rest = make(chan string, 1)

	go func() {
		r := bufio.NewReader(ready)

		s, err := r.ReadString('\n')
		if err != nil {
			s += " (" + err.Error() + ")" // never READY
		}

		line <- s

		rest, err := io.ReadAll(io.LimitReader(r, 4096))
		if err != nil {
			rest = append(rest, " ("+err.Error()+")"...)
		}

		pr.rest <- string(rest)
	}()

	select {
	case s := <-line:
		if s != "READY\n" {
			t.Fatalf("the peer's HTTP server did not bind every listener: %q\n%s", s, failed())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the peer's HTTP server did not say it was ready within 30 seconds\n%s", failed())
	}

	return pr
}

// allow lets the peer accept a key for its address in the tunnel.
func (pr *tunnelPeerHost) allow(t *testing.T, pub, addr string) {
	t.Helper()

	pr.wg.uapi(t, "set=1\npublic_key="+pub+"\nallowed_ip="+addr+"\n\n")
}

// counter is how many packets one of peerCounters has counted.
func (pr *tunnelPeerHost) counter(t *testing.T, name string) int64 {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "ip", "netns", "exec", pr.ns, "nft", "list", "counter", "inet",
		"billet_tunpeer", name).Output()
	if err != nil {
		t.Fatalf("read the peer's %s counter: %v", name, err)
	}

	m := regexp.MustCompile(`packets (\d+) bytes`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("the peer's %s counter reads %q", name, out)
	}

	n, err := strconv.ParseInt(string(m[1]), 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// raw is what the peer's server logged so far.
func (pr *tunnelPeerHost) raw(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(pr.dir, "requests.log"))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// requests is what the peer's server has logged so far, each whole line parsed: a last line
// without its newline is one the server is still writing.
func (pr *tunnelPeerHost) requests(t *testing.T) []peerRequest {
	t.Helper()

	return pr.parse(t, false)
}

// finalRequests is the whole log of a server that has exited: every byte of it must parse.
func (pr *tunnelPeerHost) finalRequests(t *testing.T) []peerRequest {
	t.Helper()

	return pr.parse(t, true)
}

func (pr *tunnelPeerHost) parse(t *testing.T, final bool) []peerRequest {
	t.Helper()

	var all []peerRequest

	for line := range strings.Lines(pr.raw(t)) {
		if !strings.HasSuffix(line, "\n") {
			if final {
				t.Fatalf("the peer's log ends in a line its server never finished: %q", line)
			}

			break
		}

		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("the peer logged a line this test cannot read: %q", line)
		}

		at, err := netip.ParseAddrPort(fields[0])
		if err != nil {
			t.Fatalf("the peer logged an address this test cannot read: %q", line)
		}

		from, err := netip.ParseAddr(fields[1])
		if err != nil {
			t.Fatalf("the peer logged a source this test cannot read: %q", line)
		}

		all = append(all, peerRequest{at: at, from: from, tag: fields[2]})
	}

	return all
}

// saw is whether the peer logged tag arriving at at from an address from accepts.
func (pr *tunnelPeerHost) saw(t *testing.T, at netip.AddrPort, from func(netip.Addr) bool, tag string) bool {
	t.Helper()

	for _, r := range pr.requests(t) {
		if r.at == at && r.tag == tag && from(r.from) {
			return true
		}
	}

	return false
}
