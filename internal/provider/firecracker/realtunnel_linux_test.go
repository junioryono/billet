//go:build linux

package firecracker

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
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
// and its private one inside the tunnel, with each tunnel client's address there.
const (
	tunnelListed    = "198.51.100.2"
	tunnelUnlisted  = "198.51.100.6"
	tunnelPeer      = "10.77.0.1"
	tunnelTrusted   = "10.77.0.2"
	tunnelUntrusted = "10.77.0.3"
	tunnelControl   = "10.77.0.4"
	sandboxSide     = "198.51.100.1"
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

// A GUEST'S OWN TUNNEL REACHES WHAT ITS PEER ROUTES, AND ITS OUTER TRAFFIC IS JUDGED BY ITS
// EGRESS (#1381), on a real kernel built with TUN, through the real jailer and the real egress
// host, against a WireGuard peer in a network namespace of its own.
//
// The host first proves every path a probe will be refused on works when nothing refuses it:
// each of the peer's outer listeners answers, and a tunnel to the unlisted endpoint carries a
// request. A trusted guest, driven through its terminal, finds /dev/net/tun made at its boot,
// runs WireGuard-go to the peer's unlisted address and reaches nothing, then to its listed
// address and reaches the peer's private address through the tunnel. An untrusted CI job on an
// untrusted bridge runs the same probes as its own job, before and with a tunnel, reporting
// each step it completed and each probe's exit status: what reached the peer (where it
// arrived, where from) and what each tap refused are read on the host, once the guests are
// gone and the peer's server has stopped, and the job's reach is what its list allows either
// way.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WIREGUARD_GO; its kernel is
// BILLET_TEST_KERNEL, which must be one built with TUN.
func TestRealFirecrackerAGuestsTunnelIsJudgedByItsEgress(t *testing.T) { //nolint:paralleltest // it owns network namespaces and the sandbox's routes.
	wg := os.Getenv("BILLET_TEST_WIREGUARD_GO")
	if wg == "" {
		t.Skip("set BILLET_TEST_WIREGUARD_GO to WireGuard-go built from " + wireGuardGo + " to run this")
	}

	env := requireRealHost(t)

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

	peer := startTunnelPeer(t, wg, tag)
	proveTheRefusedPathsWork(t, wg, tag, peer)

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
		"sleep 3; curl -s -m 10 -o /dev/null "+peerURL(tunnelPeer, portInside, "trusted-unlisted"))
	mustExit("reach the unlisted address directly", curlCouldNotConnect,
		"curl -s -m 8 -o /dev/null "+peerURL(tunnelUnlisted, portTrustedDirect, "trusted-direct"))

	// THE SAME CLIENT POINTED AT THE LISTED ADDRESS reaches the peer's private address.
	mustExit("repoint the tunnel at the listed endpoint", 0, "sudo python3 -I -c "+shellQuote(uapiScript("wg0",
		"set=1\npublic_key="+peer.key.pub+"\nendpoint="+tunnelListed+":51820\n\n")))
	mustExit("reach the peer through the tunnel", 0, "curl -sf -m 20 --retry 5 --retry-all-errors -o /dev/null "+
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
	fromUntrusted := func(a netip.Addr) bool { return untrustedNet.Contains(a) }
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

	// THE PEER'S LOG IS READ WHOLE once nothing more can reach it: both guests are gone and
	// its server has stopped, so no handler still running can add a line after the scan.
	peer.server.end(t)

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

	for _, r := range peer.requests(t) {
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
// side of the peer's veth, and a tunnel from a control namespace of its own to the unlisted
// endpoint carries a request to the peer's inside. So a probe the peer never saw was refused,
// not unanswered.
func proveTheRefusedPathsWork(t *testing.T, wg, tag string, peer *tunnelPeerHost) {
	t.Helper()

	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

	for _, port := range []uint16{portListed, portTrustedDirect, portUntrustedBefore, portUntrustedAfter} {
		addr := tunnelUnlisted
		if port == portListed {
			addr = tunnelListed
		}

		resp, err := client.Get(peerURL(addr, port, "host-check"))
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
	ns := "billet-tunctl-" + tag
	sandboxEnd, nsEnd := "btc"+tag, "btd"+tag
	run := commandRunner(t)

	run("ip", "netns", "add", ns)
	t.Cleanup(func() { removeNetns(t, ns) })
	run("ip", "link", "add", sandboxEnd, "type", "veth", "peer", "name", nsEnd, "netns", ns)
	t.Cleanup(func() { removeLink(t, sandboxEnd) })
	run("ip", "addr", "add", "192.0.2.1/30", "dev", sandboxEnd)
	run("ip", "link", "set", sandboxEnd, "up")
	run("ip", "-n", ns, "link", "set", "lo", "up")
	run("ip", "-n", ns, "addr", "add", "192.0.2.2/30", "dev", nsEnd)
	run("ip", "-n", ns, "link", "set", nsEnd, "up")
	run("ip", "-n", ns, "route", "add", "default", "via", "192.0.2.1")

	key := tunnelKey(t)
	iface := "btk" + tag
	startWireGuard(t, wg, ns, iface, "the control client's WireGuard-go")
	uapiAt(t, iface, "set=1\nprivate_key="+key.priv+"\npublic_key="+peer.key.pub+"\nendpoint="+tunnelUnlisted+
		":51820\nallowed_ip=10.77.0.0/24\n\n")
	run("ip", "-n", ns, "addr", "add", tunnelControl+"/24", "dev", iface)
	run("ip", "-n", ns, "link", "set", iface, "up")
	peer.allow(t, key.pub, tunnelControl+"/32")

	run("ip", "netns", "exec", ns, "curl", "-sf", "-m", "10", "--retry", "5", "--retry-all-errors", "--noproxy", "*",
		"-o", "/dev/null", peerURL(tunnelPeer, portInside, "host-check-tunnel"))

	inside := netip.AddrPortFrom(netip.MustParseAddr(tunnelPeer), portInside)
	if !peer.saw(t, inside, func(a netip.Addr) bool { return a == netip.MustParseAddr(tunnelControl) },
		"host-check-tunnel") {
		t.Fatal("a tunnel to the unlisted endpoint carried the host's request and the peer did not log it")
	}

	t.Logf("MEASURED: with nothing judging it, a tunnel to %s carries a request to %s", tunnelUnlisted, tunnelPeer)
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

// removeLink deletes an interface this test made.
func removeLink(t *testing.T, name string) {
	t.Helper()

	if out, err := exec.Command("ip", "link", "del", name).CombinedOutput(); err != nil { //nolint:noctx // cleanup after the test's context
		t.Errorf("cleanup: remove %s: %v: %s", name, err, out)
	}
}

// removeNetns deletes a namespace this test made, once every process it started there has
// been reaped by its handle; anything still in it is reported and left alone, since nothing
// proves which process a pid names by now.
func removeNetns(t *testing.T, name string) {
	t.Helper()

	out, err := exec.Command("ip", "netns", "pids", name).Output() //nolint:noctx // cleanup after the test's context
	if err != nil {
		t.Errorf("cleanup: list the processes in %s: %v", name, err)
	} else if pids := strings.Fields(string(out)); len(pids) > 0 {
		t.Errorf("cleanup: %d processes this test did not start are in %s; left alone", len(pids), name)
	}

	if out, err := exec.Command("ip", "netns", "del", name).CombinedOutput(); err != nil { //nolint:noctx // as above
		t.Errorf("cleanup: remove the namespace %s: %v: %s", name, err, out)
	}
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
	t.Cleanup(func() { removeLink(t, name) })
	run("ip", "addr", "add", untrustedSubnet+".1/24", "dev", name)
	run("ip", "link", "set", name, "up")

	if os.Getenv(realsandbox.EnvGuard) != "" {
		element := "{ \"" + name + "\" }"

		run("nft", "add", "element", "inet", "billet_guard", "guest_ifaces", element)
		t.Cleanup(func() {
			out, err := exec.Command("nft", "delete", "element", "inet", "billet_guard", "guest_ifaces", element). //nolint:noctx // cleanup after the test's context
																CombinedOutput()
			if err != nil {
				t.Errorf("cleanup: take %s out of the guard's guest interfaces: %v: %s", name, err, out)
			}
		})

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
	what   string
	cmd    *exec.Cmd
	reaped chan struct{}
	stop   sync.Once
}

// startHeld starts cmd as a heldChild and ends it at the test's cleanup.
func startHeld(t *testing.T, what string, cmd *exec.Cmd) *heldChild {
	t.Helper()

	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	h := &heldChild{what: what, cmd: cmd, reaped: make(chan struct{})}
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

		_ = cmd.Wait() // its status is a signal's; what matters is that it was reaped

		close(h.reaped)
	}()

	if err := <-started; err != nil {
		t.Fatalf("start %s: %v", what, err)
	}

	t.Cleanup(func() { h.end(t) })

	return h
}

// end stops the child: SIGTERM, then SIGKILL after 10 seconds, and waits at most 10 more for
// its reap.
func (h *heldChild) end(t *testing.T) {
	t.Helper()

	h.stop.Do(func() {
		if err := h.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop %s: %v", h.what, err)
		}

		select {
		case <-h.reaped:
			return
		case <-time.After(10 * time.Second):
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

// wireGuardDir is where WireGuard-go keeps its control sockets, in the host's /run.
const wireGuardDir = "/var/run/wireguard"

// wireGuardSocket is where WireGuard-go keeps iface's control socket.
func wireGuardSocket(iface string) string { return wireGuardDir + "/" + iface + ".sock" }

// startWireGuard runs WireGuard-go in the foreground as iface in namespace ns, held by its
// handle, and waits for its control socket. The socket must not be there before; at cleanup,
// after the process is reaped, it is removed only if it is still the one this process made.
func startWireGuard(t *testing.T, wg, ns, iface, what string) {
	t.Helper()

	sock := wireGuardSocket(iface)
	if _, err := os.Lstat(sock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is there before this test made it, or could not be read (%v)", sock, err)
	}

	// THE DIRECTORY, WHEN WIREGUARD-GO MAKES IT HERE, IS REMOVED LAST, and only empty:
	// another process's socket in it keeps it.
	if _, err := os.Lstat(wireGuardDir); errors.Is(err, fs.ErrNotExist) {
		t.Cleanup(func() {
			if err := os.Remove(wireGuardDir); err != nil && !errors.Is(err, fs.ErrNotExist) &&
				!errors.Is(err, syscall.ENOTEMPTY) {
				t.Errorf("cleanup: remove %s: %v", wireGuardDir, err)
			}
		})
	} else if err != nil {
		t.Fatalf("read %s: %v", wireGuardDir, err)
	}

	logFile, err := os.Create(filepath.Join(t.TempDir(), iface+".log"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = logFile.Close() })

	cmd := exec.Command("ip", "netns", "exec", ns, wg, "-f", iface) //nolint:noctx,gosec // the test's own binary and namespace, ended by its handle
	cmd.Stdout, cmd.Stderr = logFile, logFile

	var made os.FileInfo

	// REGISTERED BEFORE THE PROCESS'S OWN, SO IT RUNS AFTER THE REAP.
	t.Cleanup(func() {
		if made == nil {
			return
		}

		now, err := os.Lstat(sock)

		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			t.Errorf("cleanup: read %s: %v", sock, err)
		case !os.SameFile(now, made):
			t.Errorf("cleanup: %s is no longer the socket %s made; left alone", sock, what)
		default:
			if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("cleanup: remove %s: %v", sock, err)
			}
		}
	})

	startHeld(t, what, cmd)

	for i := 0; ; i++ {
		if fi, err := os.Lstat(sock); err == nil && fi.Mode().Type() == fs.ModeSocket {
			made = fi

			return
		}

		if i > 50 {
			t.Fatalf("%s made no control socket at %s", what, sock)
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// uapiAt writes request to iface's WireGuard-go control socket and fails unless it answers
// errno=0 within 10 seconds.
func uapiAt(t *testing.T, iface, request string) {
	t.Helper()

	c, err := net.DialTimeout("unix", wireGuardSocket(iface), 10*time.Second)
	if err != nil {
		t.Fatalf("reach %s's WireGuard-go: %v", iface, err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, request); err != nil {
		t.Fatalf("write to %s's WireGuard-go: %v", iface, err)
	}

	buf := make([]byte, 4096)

	n, err := c.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "errno=0\n") {
		t.Fatalf("%s's WireGuard-go refused a setting (%v)", iface, err)
	}
}

// uapiScript is a Python program that writes request to WireGuard-go's control socket for
// iface, and fails unless it answers errno=0 within 10 seconds.
func uapiScript(iface, request string) string {
	return "import base64,socket,sys\ns=socket.socket(socket.AF_UNIX)\ns.settimeout(10)\ns.connect('" +
		wireGuardSocket(iface) + "')\ns.sendall(base64.b64decode('" + base64.StdEncoding.EncodeToString([]byte(request)) +
		"'))\nr=s.recv(4096).decode()\nsys.exit(0 if 'errno=0' in r else 1)\n"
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

	return "set -e; curl -sf -m 30 -o /tmp/wireguard-go http://" + net.JoinHostPort(tunnelListed,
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

	return "report() { curl -s -m 8 -o /dev/null \"" + reportURL + "$1\" || true; }\n" +
		"probe() { curl -s -m \"$2\" -o /dev/null \"$1\"; report \"$3-exit-$?\"; }\n" +
		"probe " + peerURL(tunnelListed, portListed, "u-a-listed") + " 8 u-a-listed\n" +
		"probe " + peerURL(tunnelUnlisted, portUntrustedBefore, "u-a-unlisted") + " 8 u-a-unlisted\n" +
		"if bash -c " + shellQuote(tunnelClientScript(key, peerPub, tunnelUntrusted, tunnelUnlisted)) +
		"; then report u-b-setup-ok; fi\n" +
		"sleep 3\n" +
		"probe " + peerURL(tunnelPeer, portInside, "u-b-unlisted-tunnel") + " 10 u-b-unlisted-tunnel\n" +
		"if sudo python3 -I -c " + shellQuote(repoint) + "; then report u-c-repointed; fi\n" +
		"curl -s -m 20 --retry 5 --retry-all-errors -o /dev/null " + peerURL(tunnelPeer, portInside, "u-c-through") +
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
		<-got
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
// its standard output once every listener is bound.
const peerServer = `import http.server, sys, threading
root, logpath = sys.argv[1], sys.argv[2]
log = open(logpath, "a", buffering=1)
lock = threading.Lock()
class H(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **k):
        super().__init__(*a, directory=root, **k)
    def log_message(self, fmt, *args):
        at = self.server.server_address
        path = getattr(self, "path", "-")
        tag = path.split("?", 1)[1] if "?" in path else "-"
        with lock:
            log.write("%s:%d %s %s\n" % (at[0], at[1], self.client_address[0], tag))
for spec in sys.argv[3:]:
    addr, port = spec.rsplit(":", 1)
    s = http.server.ThreadingHTTPServer((addr, int(port)), H)
    threading.Thread(target=s.serve_forever, daemon=True).start()
print("READY", flush=True)
threading.Event().wait()
`

// tunnelPeerHost is the WireGuard peer and HTTP server the guests reach: a network namespace
// of its own, joined to the sandbox's by a veth, holding the listed and the unlisted outer
// addresses, WireGuard-go listening on both with the tunnel's /24 inside, and peerServer.
type tunnelPeerHost struct {
	ns, dir, iface string
	key            tunnelKeyPair
	server         *heldChild
}

// peerRequest is one request the peer's server logged.
type peerRequest struct {
	at   netip.AddrPort
	from netip.Addr
	tag  string
}

func startTunnelPeer(t *testing.T, wg, tag string) *tunnelPeerHost {
	t.Helper()

	pr := &tunnelPeerHost{ns: "billet-tunpeer-" + tag, dir: t.TempDir(), iface: "btw" + tag, key: tunnelKey(t)}
	hostEnd, peerEnd := "btv"+tag, "btp"+tag
	run := commandRunner(t)

	// THE NAMESPACE IS THIS TEST'S ONLY ONCE ITS ADD SUCCEEDED.
	run("ip", "netns", "add", pr.ns)
	t.Cleanup(func() { removeNetns(t, pr.ns) })
	run("ip", "link", "add", hostEnd, "type", "veth", "peer", "name", peerEnd, "netns", pr.ns)
	t.Cleanup(func() { removeLink(t, hostEnd) })
	run("ip", "addr", "add", sandboxSide+"/24", "dev", hostEnd)
	run("ip", "link", "set", hostEnd, "up")
	run("ip", "-n", pr.ns, "link", "set", "lo", "up")
	run("ip", "-n", pr.ns, "addr", "add", tunnelListed+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "addr", "add", tunnelUnlisted+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "link", "set", peerEnd, "up")
	run("ip", "-n", pr.ns, "route", "add", "default", "via", sandboxSide)

	// WIREGUARD-GO AS THE PEER, listening on both outer addresses with the tunnel's /24
	// inside.
	startWireGuard(t, wg, pr.ns, pr.iface, "the peer's WireGuard-go")
	uapiAt(t, pr.iface, "set=1\nprivate_key="+pr.key.priv+"\nlisten_port=51820\n\n")
	run("ip", "-n", pr.ns, "addr", "add", tunnelPeer+"/24", "dev", pr.iface)
	run("ip", "-n", pr.ns, "link", "set", pr.iface, "up")

	// WHAT IT SERVES: the client, and a marker each probe asks for, on each listener.
	body, err := os.ReadFile(wg)
	if err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string][]byte{"wireguard-go": body, "marker.txt": []byte("marker\n")} {
		if err := os.WriteFile(filepath.Join(pr.dir, name), content, 0o644); err != nil { //nolint:gosec // G306: served to the guests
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

	cmd := exec.Command("ip", append([]string{"netns", "exec", pr.ns, //nolint:noctx,gosec // the test's own namespace and script, ended by its handle
		"python3", "-I", script, pr.dir, filepath.Join(pr.dir, "requests.log")}, listeners...)...)

	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	stderr := filepath.Join(t.TempDir(), "peer-server.err")

	errFile, err := os.Create(stderr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = errFile.Close() })

	cmd.Stderr = errFile
	pr.server = startHeld(t, "the peer's HTTP server", cmd)

	// failed is the server's own standard error, the test's process and not a guest's.
	failed := func() string {
		raw, err := os.ReadFile(stderr)
		if err != nil {
			return "its standard error could not be read: " + err.Error()
		}

		return string(raw)
	}

	line := make(chan string, 1)

	go func() {
		s, _ := bufio.NewReader(ready).ReadString('\n') // an error is a line that is not READY
		line <- s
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

	uapiAt(t, pr.iface, "set=1\npublic_key="+pub+"\nallowed_ip="+addr+"\n\n")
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

// requests is what the peer's server logged so far, each whole line parsed; a line it
// cannot parse fails the test.
func (pr *tunnelPeerHost) requests(t *testing.T) []peerRequest {
	t.Helper()

	var all []peerRequest

	for line := range strings.Lines(pr.raw(t)) {
		// A LAST LINE WITHOUT ITS NEWLINE is one the server is still writing.
		if !strings.HasSuffix(line, "\n") {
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
