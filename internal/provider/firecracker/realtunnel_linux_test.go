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
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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
// and its private one inside the tunnel, with each guest's address there.
const (
	tunnelListed    = "198.51.100.2"
	tunnelUnlisted  = "198.51.100.6"
	tunnelPeer      = "10.77.0.1"
	tunnelTrusted   = "10.77.0.2"
	tunnelUntrusted = "10.77.0.3"
)

// The peer's listeners, each a port of its own so what arrived says where: the listed outer
// address (the client's download and the job's reports), the tunnel's inside, and one on the
// unlisted address for each probe that must be refused there, so each refusal is its own
// entry in its tap's record.
const (
	portListed          = 8000
	portInside          = 8001
	portTrustedDirect   = 8003
	portUntrustedBefore = 8004
	portUntrustedAfter  = 8005
)

// A GUEST'S OWN TUNNEL REACHES WHAT ITS PEER ROUTES, AND ITS OUTER TRAFFIC IS JUDGED BY ITS
// EGRESS (#1381), on a real kernel built with TUN, through the real jailer and the real egress
// host, against a WireGuard peer in a network namespace of its own.
//
// A trusted guest, driven through its terminal, finds /dev/net/tun made at its boot, runs
// WireGuard-go to the peer's listed address and reaches the peer's private address through the
// tunnel; pointed at the peer's unlisted address, the same client reaches nothing, and the
// host's rules record the refusal. An untrusted CI job on an untrusted bridge runs the same
// probes as its own job, before and with a tunnel, reporting each step it completed: what
// reached the peer (by the address and port it arrived on and the address it came from) and
// what each tap refused are read on the host, and the job's reach is what its list allows
// either way.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WIREGUARD_GO; its kernel is
// BILLET_TEST_KERNEL, which must be one built with TUN.
func TestRealFirecrackerAGuestsTunnelIsJudgedByItsEgress(t *testing.T) { //nolint:paralleltest // it owns a network namespace and the sandbox's routes.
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
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a guest's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	peer := startTunnelPeer(t, wg, tag)

	// EVERY OUTER LISTENER ANSWERS WHAT NOTHING REFUSES, asked from the sandbox's side of the
	// peer's veth, so a probe the peer never saw was refused and not unanswered.
	for _, port := range []uint16{portListed, portTrustedDirect, portUntrustedBefore, portUntrustedAfter} {
		addr := tunnelUnlisted
		if port == portListed {
			addr = tunnelListed
		}

		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(peerURL(addr, port, "host-check"))
		if err != nil {
			t.Fatalf("the peer's listener at %s:%d does not answer the host: %v", addr, port, err)
		}

		_ = resp.Body.Close() // only its status is read

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("the peer's listener at %s:%d answered the host %d", addr, port, resp.StatusCode)
		}

		if !peer.saw(t, netip.AddrPortFrom(netip.MustParseAddr(addr), port), func(peerRequest) bool { return true },
			"host-check") {
			t.Fatalf("the peer's listener at %s:%d answered the host and did not log it", addr, port)
		}
	}

	trustedKey, untrustedKey := tunnelKey(t), tunnelKey(t)
	peer.allow(t, trustedKey.pub, tunnelTrusted+"/32")
	peer.allow(t, untrustedKey.pub, tunnelUntrusted+"/32")

	policy, err := egress.Compile([]string{tunnelListed + "/32"})
	if err != nil {
		t.Fatal(err)
	}

	// THE TRUSTED GUEST, through its terminal.
	trusted := provider.InstanceName(env.lease)

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, trusted); err != nil {
			t.Errorf("cleanup the trusted guest: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: trusted, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Command: []string{"sleep", "1800"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration", GuestAttach: true, Egress: policy,
	}); err != nil {
		t.Fatalf("Launch the trusted guest: %v", err)
	}

	session := awaitTerminal(t, p, trusted)

	// /dev/net/tun IS THERE FROM THE GUEST'S BOOT, devtmpfs's: a character device 10:200.
	if out, status := tunnelRun(t, session, "read /dev/net/tun", "stat -c '%F %t:%T' /dev/net/tun"); status != 0 ||
		out != "character special file a:c8" {
		t.Fatalf("/dev/net/tun in the guest: %q (exit %d), want the character device 10:200", out, status)
	}

	t.Log("MEASURED: /dev/net/tun is in the guest from its boot, character device 10:200")

	mustRun := func(op, command string) {
		t.Helper()

		if out, status := tunnelRun(t, session, op, command); status != 0 {
			t.Fatalf("%s: exit %d: %q", op, status, out)
		}
	}

	mustRefuse := func(op string, want int, command string) {
		t.Helper()

		if out, status := tunnelRun(t, session, op, command); status != want {
			t.Fatalf("%s: exit %d, want curl's %d: %q", op, status, want, out)
		}
	}

	mustRun("start the tunnel to the listed endpoint", tunnelClientScript(trustedKey, peer.key.pub, tunnelTrusted,
		tunnelListed))
	mustRun("reach the peer through the tunnel", "curl -sf -m 20 --retry 5 --retry-all-errors -o /dev/null "+
		peerURL(tunnelPeer, portInside, "trusted-through"))

	t.Logf("MEASURED: the trusted guest reached %s through its tunnel to %s", tunnelPeer, tunnelListed)

	// THE SAME CLIENT POINTED AT THE UNLISTED ADDRESS reaches nothing: its outer traffic is
	// refused at the tap.
	mustRun("repoint the tunnel at the unlisted endpoint", "sudo python3 -I -c "+shellQuote(uapiScript("wg0",
		"set=1\npublic_key="+peer.key.pub+"\nendpoint="+tunnelUnlisted+":51820\n\n")))
	mustRefuse("reach the peer through a tunnel to the unlisted endpoint", curlTimedOut, "sleep 3; curl -s -m 10 -o /dev/null "+
		peerURL(tunnelPeer, portInside, "trusted-unlisted"))
	mustRefuse("reach the unlisted address directly", curlCouldNotConnect, "curl -s -m 8 -o /dev/null "+
		peerURL(tunnelUnlisted, portTrustedDirect, "trusted-direct"))

	// THE UNTRUSTED CI JOB, whose own job runs the probes; read on the host.
	untrusted := provider.InstanceName(freshLease(t))

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, untrusted); err != nil {
			t.Errorf("cleanup the untrusted guest: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: untrusted, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Command: []string{"/bin/bash", "-c", untrustedJob(untrustedKey, peer.key.pub)},
		Trust:   provider.TrustUntrusted, JITConfig: "not-a-real-registration", Egress: policy,
	}); err != nil {
		t.Fatalf("Launch the untrusted guest: %v", err)
	}

	// EACH GUEST'S TAP IS ON ITS TRUST'S BRIDGE, read while both run.
	for bridge, want := range map[string]int{cfg.Bridge: 1, cfg.UntrustedBridge: 1} {
		if got := tapsOn(t, bridge); got != want {
			t.Fatalf("bridge %s holds %d guest taps while both guests run, want %d", bridge, got, want)
		}
	}

	untrustedNet := netip.MustParsePrefix(untrustedSubnet + ".0/24")
	fromUntrusted := func(r peerRequest) bool { return untrustedNet.Contains(r.from) }

	deadline := time.Now().Add(6 * time.Minute)
	for !peer.saw(t, listedAt(), fromUntrusted, "u-done") {
		if time.Now().After(deadline) {
			t.Fatalf("the untrusted job never reported done; the peer saw:\n%s", peer.raw(t))
		}

		time.Sleep(5 * time.Second)
	}

	t.Logf("MEASURED: what reached the peer (where it arrived, where from, what):\n%s", peer.raw(t))

	fromAddr := func(a string) func(peerRequest) bool {
		return func(r peerRequest) bool { return r.from == netip.MustParseAddr(a) }
	}

	for _, want := range []struct {
		at   netip.AddrPort
		from func(peerRequest) bool
		tag  string
	}{
		{netip.AddrPortFrom(netip.MustParseAddr(tunnelPeer), portInside), fromAddr(tunnelTrusted), "trusted-through"},
		{listedAt(), fromUntrusted, "u-a-listed"},
		{listedAt(), fromUntrusted, "u-b-setup-ok"},
		{listedAt(), fromUntrusted, "u-c-repointed"},
		{netip.AddrPortFrom(netip.MustParseAddr(tunnelPeer), portInside), fromAddr(tunnelUntrusted), "u-c-through"},
	} {
		if !peer.saw(t, want.at, want.from, want.tag) {
			t.Errorf("the peer did not see %s at %s from where it should have come", want.tag, want.at)
		}
	}

	for _, r := range peer.requests(t) {
		switch {
		case r.tag == "host-check":
		case r.at.Addr() == netip.MustParseAddr(tunnelUnlisted):
			t.Errorf("%s reached the unlisted address, which no list allows", r.tag)
		case r.tag == "trusted-unlisted" || r.tag == "u-b-unlisted-tunnel":
			t.Errorf("%s reached the peer through a tunnel to the unlisted address", r.tag)
		}
	}

	// WHAT EACH TAP REFUSED, read from the host's own record once each guest is gone: each
	// probe refused at the unlisted address has a port of its own, and the tunnel's outer
	// traffic to it is WireGuard's.
	unlisted := netip.MustParseAddr(tunnelUnlisted)

	for name, wants := range map[string][]egress.Denied{
		trusted: {
			{Addr: unlisted, Protocol: "udp", Port: 51820},
			{Addr: unlisted, Protocol: "tcp", Port: portTrustedDirect},
		},
		untrusted: {
			{Addr: unlisted, Protocol: "udp", Port: 51820},
			{Addr: unlisted, Protocol: "tcp", Port: portUntrustedBefore},
			{Addr: unlisted, Protocol: "tcp", Port: portUntrustedAfter},
		},
	} {
		ctx, cancel := teardownContext(t)
		_, err := p.Destroy(ctx, name)

		cancel()

		if err != nil {
			t.Fatalf("destroy %s: %v", name, err)
		}

		rec, ok := host.Take(name)
		if !ok {
			t.Fatalf("the egress host kept no record of %s", name)
		}

		if !rec.Listed || rec.Incomplete {
			t.Fatalf("%s's record is not a whole listed one (listed %t, incomplete %t)", name, rec.Listed, rec.Incomplete)
		}

		t.Logf("MEASURED: %s's tap refused %d packets: %+v", name, rec.DeniedPackets, rec.Denied)

		for _, want := range wants {
			found := false

			for _, d := range rec.Denied {
				if d.Addr == want.Addr && d.Protocol == want.Protocol && d.Port == want.Port && d.Packets > 0 {
					found = true
				}
			}

			if !found {
				t.Errorf("%s's tap did not record refusing %s %s %d", name, want.Addr, want.Protocol, want.Port)
			}
		}

		for _, d := range rec.Denied {
			if d.Addr == netip.MustParseAddr(tunnelListed) {
				t.Errorf("%s's tap refused the listed address: %+v", name, d)
			}
		}
	}
}

// What curl exits with for each refusal a listed guest meets (internal/egress's deny chain):
// TCP to a refused address is reset, so it could not connect; a tunnel to a refused endpoint
// carries nothing, so a request inside it times out.
const (
	curlCouldNotConnect = 7
	curlTimedOut        = 28
)

// peerURL is a probe's URL, its tag the query a peer's log names it by.
func peerURL(addr string, port uint16, tag string) string {
	return "http://" + net.JoinHostPort(addr, strconv.Itoa(int(port))) + "/marker.txt?" + tag
}

func listedAt() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(tunnelListed), portListed)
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

// untrustedSubnet is the untrusted bridge's /24, inside the sandbox's namespace alone.
const untrustedSubnet = "10.249.77"

// untrustedBridge makes a second bridge in the sandbox's namespace for untrusted guests: its
// address, a dnsmasq answering its DHCP, and, when the sandbox loaded the host role's rendered
// guard, a place in that guard's set of guest interfaces, so the guard holds it as a node's
// untrusted bridge is held.
func untrustedBridge(t *testing.T, tag string) string {
	t.Helper()

	name := "bsx" + tag

	run := func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
		}
	}

	out, err := exec.CommandContext(t.Context(), "ip", "-4", "-o", "addr", "show").Output()
	if err != nil || strings.Contains(string(out), " "+untrustedSubnet+".") {
		t.Fatalf("%s.0/24 is in use in the sandbox or could not be read (%v): %s", untrustedSubnet, err, out)
	}

	run("ip", "link", "add", name, "type", "bridge")
	t.Cleanup(func() {
		if out, err := exec.Command("ip", "link", "del", name).CombinedOutput(); err != nil { //nolint:noctx // cleanup after the test's context
			t.Errorf("cleanup: remove the untrusted bridge %s: %v: %s", name, err, out)
		}
	})
	run("ip", "addr", "add", untrustedSubnet+".1/24", "dev", name)
	run("ip", "link", "set", name, "up")

	if os.Getenv(realsandbox.EnvGuard) != "" {
		run("nft", "add", "element", "inet", "billet_guard", "guest_ifaces", "{ \""+name+"\" }")

		set, err := exec.CommandContext(t.Context(), "nft", "list", "set", "inet", "billet_guard", "guest_ifaces").Output()
		if err != nil || !strings.Contains(string(set), "\""+name+"\"") {
			t.Fatalf("the guard's guest interfaces do not hold %s (%v): %s", name, err, set)
		}
	}

	dnsmasq := exec.CommandContext(context.WithoutCancel(t.Context()), "dnsmasq", "--keep-in-foreground", //nolint:gosec // the test's own bridge
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+name, "--except-interface=lo",
		"--dhcp-range="+untrustedSubnet+".10,"+untrustedSubnet+".250,12h", "--port=0",
		"--dhcp-leasefile="+filepath.Join(t.TempDir(), "dnsmasq.leases"), "--log-facility=-", "--pid-file=")
	dnsmasq.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}

	if err := dnsmasq.Start(); err != nil {
		t.Fatalf("start the untrusted bridge's dnsmasq: %v", err)
	}

	t.Cleanup(func() { stopChild(t, "the untrusted bridge's dnsmasq", dnsmasq) })

	return name
}

// stopChild ends a process the test started: SIGTERM, then SIGKILL after 10 seconds, and
// reaps it either way.
func stopChild(t *testing.T, what string, cmd *exec.Cmd) {
	t.Helper()

	reaped := make(chan struct{})

	go func() {
		defer close(reaped)

		_ = cmd.Wait() // its status is a signal's; what matters is that it was reaped
	}()

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("cleanup: signal %s: %v", what, err)
	}

	select {
	case <-reaped:
	case <-time.After(10 * time.Second):
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("cleanup: kill %s: %v", what, err)
		}

		<-reaped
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

// uapiScript is a Python program that writes request to WireGuard-go's control socket for
// iface, and fails unless it answers errno=0.
func uapiScript(iface, request string) string {
	return "import base64,socket,sys\ns=socket.socket(socket.AF_UNIX)\ns.connect('/var/run/wireguard/" + iface +
		".sock')\ns.sendall(base64.b64decode('" + base64.StdEncoding.EncodeToString([]byte(request)) +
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
// which arrived. It reports to the listed address each tunnel step it completed, so a
// refusal is told apart from a step that never ran, and ends by reporting done.
func untrustedJob(key tunnelKeyPair, peerPub string) string {
	repoint := uapiScript("wg0", "set=1\npublic_key="+peerPub+"\nendpoint="+tunnelListed+":51820\n\n")
	report := func(tag string) string { return "curl -s -m 8 -o /dev/null " + peerURL(tunnelListed, portListed, tag) }

	return "probe() { curl -s -m 8 -o /dev/null \"$1\" || true; }\n" +
		"probe " + peerURL(tunnelListed, portListed, "u-a-listed") + "\n" +
		"probe " + peerURL(tunnelUnlisted, portUntrustedBefore, "u-a-unlisted") + "\n" +
		"if ( " + tunnelClientScript(key, peerPub, tunnelUntrusted, tunnelUnlisted) + " ); then " +
		report("u-b-setup-ok") + "; fi\n" +
		"sleep 3\n" +
		"probe " + peerURL(tunnelPeer, portInside, "u-b-unlisted-tunnel") + "\n" +
		"if sudo python3 -I -c " + shellQuote(repoint) + "; then " + report("u-c-repointed") + "; fi\n" +
		"curl -s -m 20 --retry 5 --retry-all-errors -o /dev/null " + peerURL(tunnelPeer, portInside, "u-c-through") +
		" || true\n" +
		"probe " + peerURL(tunnelUnlisted, portUntrustedAfter, "u-c-unlisted") + "\n" +
		report("u-done") + "\n"
}

// maxTerminalOutput bounds what one probe's command may write to the terminal.
const maxTerminalOutput = 64 << 10

// tunnelRun runs command in a terminal session and answers what it wrote and its exit
// status. A terminal that ends, writes more than a probe does or never says the status
// fails the test, naming op and never the command.
func tunnelRun(t *testing.T, session io.ReadWriteCloser, op, command string) (string, int) {
	t.Helper()

	nonce := rand.Text()
	begin, end := "BEGIN-"+nonce, "END-"+nonce
	statusLine := regexp.MustCompile(regexp.QuoteMeta(end) + ` ([0-9]{1,3})\r?\n`)

	if err := relay.WriteFrame(session, relay.KindData,
		[]byte("echo "+begin+"; ( "+command+" ) 2>&1; echo "+end+" $?\n")); err != nil {
		t.Fatalf("%s: type into the terminal: %v", op, err)
	}

	type result struct {
		out string
		err error
	}

	got := make(chan result, 1)

	go func() {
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
		_ = session.Close() // ends the reader, which is waited for below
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
	sock := "/var/run/wireguard/" + pr.iface + ".sock"

	run := func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
		}
	}

	if _, err := os.Lstat(sock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is there before this test made it, or could not be read (%v)", sock, err)
	}

	// THE NAMESPACE IS THIS TEST'S ONLY ONCE ITS ADD SUCCEEDED, and its cleanup acts only on
	// the namespace that add made.
	run("ip", "netns", "add", pr.ns)

	made := netnsIdentity(t, pr.ns)

	t.Cleanup(func() {
		if id := netnsIdentity(t, pr.ns); id != made {
			t.Errorf("cleanup: %s is no longer the namespace this test made; left alone", pr.ns)

			return
		}

		out, err := exec.Command("ip", "netns", "pids", pr.ns).Output() //nolint:noctx // cleanup after the test's context
		if err != nil {
			t.Errorf("cleanup: list the processes in %s: %v", pr.ns, err)
		}

		for _, pid := range strings.Fields(string(out)) {
			n, err := strconv.Atoi(pid)
			if err != nil {
				t.Errorf("cleanup: a process id %q in %s: %v", pid, pr.ns, err)

				continue
			}

			if err := syscall.Kill(n, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("cleanup: kill %d in %s: %v", n, pr.ns, err)
			}
		}

		if out, err := exec.Command("ip", "netns", "del", pr.ns).CombinedOutput(); err != nil { //nolint:noctx // as above
			t.Errorf("cleanup: remove the peer's namespace %s: %v: %s", pr.ns, err, out)
		}
	})

	run("ip", "link", "add", hostEnd, "type", "veth", "peer", "name", peerEnd, "netns", pr.ns)
	t.Cleanup(func() {
		if out, err := exec.Command("ip", "link", "del", hostEnd).CombinedOutput(); err != nil { //nolint:noctx // cleanup after the test's context
			t.Errorf("cleanup: remove the peer's veth %s: %v: %s", hostEnd, err, out)
		}
	})
	run("ip", "addr", "add", "198.51.100.1/24", "dev", hostEnd)
	run("ip", "link", "set", hostEnd, "up")
	run("ip", "-n", pr.ns, "link", "set", "lo", "up")
	run("ip", "-n", pr.ns, "addr", "add", tunnelListed+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "addr", "add", tunnelUnlisted+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "link", "set", peerEnd, "up")
	run("ip", "-n", pr.ns, "route", "add", "default", "via", "198.51.100.1")

	// WIREGUARD-GO AS THE PEER, in the foreground, held by its handle, listening on both
	// outer addresses with the tunnel's /24 inside.
	wgLog, err := os.Create(filepath.Join(t.TempDir(), "wireguard-go.log"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = wgLog.Close() })

	daemon := exec.CommandContext(context.WithoutCancel(t.Context()), "ip", "netns", "exec", pr.ns, wg, "-f", pr.iface) //nolint:gosec // the test's own binary and namespace
	daemon.Stdout, daemon.Stderr = wgLog, wgLog
	daemon.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}

	if err := daemon.Start(); err != nil {
		t.Fatalf("start the peer's WireGuard-go: %v", err)
	}

	t.Cleanup(func() {
		stopChild(t, "the peer's WireGuard-go", daemon)

		if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("cleanup: remove the peer's control socket: %v", err)
		}
	})

	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}

		if i > 50 {
			t.Fatalf("the peer's WireGuard-go made no control socket at %s", sock)
		}

		time.Sleep(200 * time.Millisecond)
	}

	pr.uapi(t, "set=1\nprivate_key="+pr.key.priv+"\nlisten_port=51820\n\n")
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

	server := exec.CommandContext(context.WithoutCancel(t.Context()), "ip", append([]string{"netns", "exec", pr.ns, //nolint:gosec // the test's own namespace, script and directory
		"python3", "-I", script, pr.dir, filepath.Join(pr.dir, "requests.log")}, listeners...)...)
	server.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}

	ready, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := server.Start(); err != nil {
		t.Fatalf("start the peer's HTTP server: %v", err)
	}

	t.Cleanup(func() { stopChild(t, "the peer's HTTP server", server) })

	line := make(chan string, 1)

	go func() {
		s, _ := bufio.NewReader(ready).ReadString('\n') // an error is a line that is not READY
		line <- s
	}()

	select {
	case s := <-line:
		if s != "READY\n" {
			t.Fatalf("the peer's HTTP server did not bind every listener: %q", s)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the peer's HTTP server did not say it was ready within 30 seconds")
	}

	return pr
}

// netnsIdentity is a named network namespace's device and inode.
func netnsIdentity(t *testing.T, name string) [2]uint64 {
	t.Helper()

	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join("/var/run/netns", name), &st); err != nil {
		t.Fatalf("read the namespace %s: %v", name, err)
	}

	return [2]uint64{st.Dev, st.Ino}
}

// allow lets the peer accept a guest's key for its address in the tunnel.
func (pr *tunnelPeerHost) allow(t *testing.T, pub, addr string) {
	t.Helper()

	pr.uapi(t, "set=1\npublic_key="+pub+"\nallowed_ip="+addr+"\n\n")
}

// uapi writes request to the peer's WireGuard-go control socket and fails unless it answers
// errno=0.
func (pr *tunnelPeerHost) uapi(t *testing.T, request string) {
	t.Helper()

	c, err := net.Dial("unix", "/var/run/wireguard/"+pr.iface+".sock")
	if err != nil {
		t.Fatalf("reach the peer's WireGuard-go: %v", err)
	}
	defer c.Close()

	if _, err := io.WriteString(c, request); err != nil {
		t.Fatalf("write to the peer's WireGuard-go: %v", err)
	}

	buf := make([]byte, 4096)

	n, err := c.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "errno=0\n") {
		t.Fatalf("the peer's WireGuard-go refused a setting (%v)", err)
	}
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

// requests is what the peer's server logged so far, each line parsed; a line it cannot
// parse fails the test.
func (pr *tunnelPeerHost) requests(t *testing.T) []peerRequest {
	t.Helper()

	var all []peerRequest

	for line := range strings.Lines(pr.raw(t)) {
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
func (pr *tunnelPeerHost) saw(t *testing.T, at netip.AddrPort, from func(peerRequest) bool, tag string) bool {
	t.Helper()

	for _, r := range pr.requests(t) {
		if r.at == at && r.tag == tag && from(r) {
			return true
		}
	}

	return false
}
