//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/relay"
)

// wireGuardGo is the client this test runs in its guests and as their peer: WireGuard-go at
// golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee, its module's sum
// h1:hByBPN/P/BVzJ591rJfvNhdoL94vmBtRbnVw77QJL20= (verified by the module proxy and the
// checksum database), built CGO_ENABLED=0 for the host's machine. It is never vendored and
// never in go.mod: BILLET_TEST_WIREGUARD_GO names the binary built from that version.
const wireGuardGo = "golang.zx2c4.com/wireguard@v0.0.0-20261024220952-b3bc704ef0ee"

// The peer's addresses: its outer ones on TEST-NET-2, which the guests' egress allows one of,
// and its private one inside the tunnel.
const (
	tunnelListed   = "198.51.100.2"
	tunnelUnlisted = "198.51.100.6"
	tunnelPeer     = "10.77.0.1"
)

// A GUEST'S OWN TUNNEL REACHES WHAT ITS PEER ROUTES, AND ITS OUTER TRAFFIC IS JUDGED BY ITS
// EGRESS (#1381), on a real kernel built with TUN, through the real jailer and the real egress
// host, against a WireGuard peer in a network namespace of its own.
//
// A trusted guest, driven through its terminal, finds /dev/net/tun made at its boot, runs
// WireGuard-go to the peer's listed address and reaches the peer's private address through the
// tunnel; pointed at the peer's unlisted address, the same client reaches nothing, and the
// host's rules record the refusal. An untrusted CI job runs the same probes as its own job,
// before and with a tunnel: what reached the peer and what the tap refused are read on the
// host, from the peer's request log and the egress record, and the job's reach is what its
// list allows either way.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WIREGUARD_GO; its kernel is
// BILLET_TEST_KERNEL, which must be one built with TUN.
func TestRealFirecrackerAGuestsTunnelIsJudgedByItsEgress(t *testing.T) { //nolint:paralleltest // it owns a network namespace and the sandbox's routes.
	wg := os.Getenv("BILLET_TEST_WIREGUARD_GO")
	if wg == "" {
		t.Skip("set BILLET_TEST_WIREGUARD_GO to WireGuard-go built from " + wireGuardGo + " to run this")
	}

	env := requireRealHost(t)

	// AN UNTRUSTED BRIDGE OF ITS OWN, as a node keeps one: trust chooses the bridge a guest's
	// tap joins, and its egress rules are its tap's.
	cfg := env.cfg
	cfg.UntrustedBridge = untrustedBridge(t, cfg.Bridge)

	host := egress.NewHost(t.TempDir(), slog.Default())
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a guest's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	peer := startTunnelPeer(t, wg)

	trustedKey, untrustedKey := tunnelKey(t), tunnelKey(t)
	peer.allow(t, trustedKey.pub, "10.77.0.2/32")
	peer.allow(t, untrustedKey.pub, "10.77.0.3/32")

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
	if out, status := tunnelRun(t, session, "stat -c '%F %t:%T' /dev/net/tun"); status != "0" ||
		!strings.Contains(out, "character special file a:c8") {
		t.Fatalf("/dev/net/tun in the guest: %q (%s), want the character device 10:200", out, status)
	}

	t.Log("MEASURED: /dev/net/tun is in the guest from its boot, character device 10:200")

	setup := tunnelClientScript(trustedKey, peer.key.pub, "10.77.0.2", tunnelListed)
	if out, status := tunnelRun(t, session, setup); status != "0" {
		t.Fatalf("start WireGuard-go in the guest to the listed endpoint (%s): %s", status, out)
	}

	// THROUGH THE TUNNEL TO THE PEER'S PRIVATE ADDRESS.
	if out, status := tunnelRun(t, session, "curl -sf -m 20 --retry 5 --retry-all-errors "+
		"http://"+tunnelPeer+":8000/marker.txt?trusted-through"); status != "0" || !strings.Contains(out, peer.marker) {
		t.Fatalf("the trusted guest did not reach %s through its tunnel (%s): %q", tunnelPeer, status, out)
	}

	t.Logf("MEASURED: the trusted guest reached %s through its tunnel to %s", tunnelPeer, tunnelListed)

	// THE SAME CLIENT POINTED AT THE UNLISTED ADDRESS reaches nothing: its outer traffic is
	// refused at the tap.
	repoint := "sudo python3 -c " + shellQuote(uapiScript("wg0", "set=1\npublic_key="+peer.key.pub+
		"\nendpoint="+tunnelUnlisted+":51820\n\n"))
	if out, status := tunnelRun(t, session, repoint); status != "0" {
		t.Fatalf("repoint the guest's tunnel (%s): %s", status, out)
	}

	if out, status := tunnelRun(t, session, "sleep 3; curl -sf -m 10 http://"+tunnelPeer+
		":8000/marker.txt?trusted-unlisted"); status == "0" {
		t.Fatalf("the guest reached the peer through a tunnel to an unlisted endpoint: %q", out)
	}

	if out, status := tunnelRun(t, session, "curl -sf -m 8 http://"+tunnelUnlisted+":8000/marker.txt?trusted-direct"); status == "0" {
		t.Fatalf("the guest reached the unlisted address directly: %q", out)
	}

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

	deadline := time.Now().Add(6 * time.Minute)
	for !strings.Contains(peer.log(t), "/marker.txt?u-done") {
		if time.Now().After(deadline) {
			t.Fatalf("the untrusted job never reported done; the peer saw:\n%s", peer.log(t))
		}

		time.Sleep(5 * time.Second)
	}

	seen := peer.log(t)
	t.Logf("MEASURED: what reached the peer:\n%s", seen)

	for _, reached := range []string{"?u-a-listed", "?u-c-through", "?u-done"} {
		if !strings.Contains(seen, reached) {
			t.Errorf("the untrusted job's %s did not reach the peer, which its list allows", reached)
		}
	}

	for _, refused := range []string{"?trusted-unlisted", "?trusted-direct", "?u-a-unlisted", "?u-b-unlisted-tunnel",
		"?u-c-unlisted"} {
		if strings.Contains(seen, refused) {
			t.Errorf("%s reached the peer, which no list allows", refused)
		}
	}

	// WHAT EACH TAP REFUSED, read from the host's own record once each guest is gone.
	for name, wants := range map[string][]string{
		trusted:   {tunnelUnlisted + " udp 51820", tunnelUnlisted + " tcp 8000"},
		untrusted: {tunnelUnlisted + " udp 51820", tunnelUnlisted + " tcp 8000"},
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

		var denied []string
		for _, d := range rec.Denied {
			denied = append(denied, fmt.Sprintf("%s %s %d", d.Addr, d.Protocol, d.Port))
		}

		t.Logf("MEASURED: %s's tap refused %d packets: %v", name, rec.DeniedPackets, denied)

		for _, want := range wants {
			if !strings.Contains(strings.Join(denied, ","), want) {
				t.Errorf("%s's tap did not record refusing %s: %v", name, want, denied)
			}
		}

		for _, d := range rec.Denied {
			if d.Addr.String() == tunnelListed {
				t.Errorf("%s's tap refused the listed address: %+v", name, d)
			}
		}
	}
}

// untrustedSubnet is the untrusted bridge's /24, inside the sandbox's namespace alone.
const untrustedSubnet = "10.249.77"

// untrustedBridge makes a second bridge in the sandbox's namespace, beside trusted, for
// untrusted guests: its address, a dnsmasq answering its DHCP, and a place in the guard's
// set of guest interfaces when the sandbox loaded the host role's rendered guard, so the
// guard holds it as a node's untrusted bridge is held.
func untrustedBridge(t *testing.T, trusted string) string {
	t.Helper()

	name := "bsu" + strings.TrimPrefix(trusted, "bst")
	if len(name) > 15 {
		t.Fatalf("the untrusted bridge's name %q is longer than an interface's", name)
	}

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

	if exec.CommandContext(t.Context(), "nft", "list", "set", "inet", "billet_guard", "guest_ifaces").Run() == nil {
		run("nft", "add", "element", "inet", "billet_guard", "guest_ifaces", "{ \""+name+"\" }")
	}

	dnsmasq := exec.CommandContext(context.WithoutCancel(t.Context()), "dnsmasq", "--keep-in-foreground", //nolint:gosec // the test's own bridge
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+name, "--except-interface=lo",
		"--dhcp-range="+untrustedSubnet+".10,"+untrustedSubnet+".250,12h", "--port=0",
		"--dhcp-leasefile="+filepath.Join(t.TempDir(), "dnsmasq.leases"), "--log-facility=-", "--pid-file=")
	if err := dnsmasq.Start(); err != nil {
		t.Fatalf("start the untrusted bridge's dnsmasq: %v", err)
	}

	t.Cleanup(func() {
		_ = dnsmasq.Process.Kill()
		_ = dnsmasq.Wait()
	})

	return name
}

// tunnelKeyPair is a WireGuard key pair, each half as WireGuard's UAPI writes it (hex), and
// the private half as base64 too.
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
// wg0 addr.
func tunnelClientScript(key tunnelKeyPair, peerPub, addr, endpoint string) string {
	uapi := uapiScript("wg0", "set=1\nprivate_key="+key.priv+"\npublic_key="+peerPub+
		"\nendpoint="+endpoint+":51820\nallowed_ip=10.77.0.0/24\npersistent_keepalive_interval=1\n\n")

	return "set -e; curl -sf -m 30 -o /tmp/wireguard-go http://" + tunnelListed + ":8000/wireguard-go; " +
		"chmod 0755 /tmp/wireguard-go; sudo /tmp/wireguard-go wg0; " +
		"for i in $(seq 50); do [ -S /var/run/wireguard/wg0.sock ] && break; sleep 0.2; done; " +
		"sudo python3 -c " + shellQuote(uapi) + "; sudo ip addr add " + addr + "/24 dev wg0; sudo ip link set wg0 up"
}

// untrustedJob is a CI job's own script: probes without a tunnel, with one to the peer's
// unlisted address, and with one to its listed address, each tagged so the peer's log says
// which arrived; then done.
func untrustedJob(key tunnelKeyPair, peerPub string) string {
	probe := func(url string) string { return "curl -s -m 8 -o /dev/null " + url + " || true; " }

	repoint := uapiScript("wg0", "set=1\npublic_key="+peerPub+"\nendpoint="+tunnelListed+
		":51820\n\n")

	return probe("http://"+tunnelListed+":8000/marker.txt?u-a-listed") +
		probe("http://"+tunnelUnlisted+":8000/marker.txt?u-a-unlisted") +
		probe("http://169.254.169.254/latest/meta-data/") +
		"( " + tunnelClientScript(key, peerPub, "10.77.0.3", tunnelUnlisted) + " ) || true; sleep 3; " +
		probe("http://"+tunnelPeer+":8000/marker.txt?u-b-unlisted-tunnel") +
		"sudo python3 -c " + shellQuote(repoint) + " || true; sleep 3; " +
		"curl -s -m 20 --retry 5 --retry-all-errors -o /dev/null http://" + tunnelPeer +
		":8000/marker.txt?u-c-through || true; " +
		probe("http://"+tunnelUnlisted+":8000/marker.txt?u-c-unlisted") +
		probe("http://"+tunnelListed+":8000/marker.txt?u-done")
}

// tunnelRun runs command in a terminal session and answers its output and exit status.
func tunnelRun(t *testing.T, session io.ReadWriter, command string) (string, string) {
	t.Helper()

	nonce := hex.EncodeToString([]byte(time.Now().Format("150405.000000")))
	begin, end := "BEGIN-"+nonce, "END-"+nonce

	if err := relay.WriteFrame(session, relay.KindData,
		[]byte("echo "+begin+"; ( "+command+" ) 2>&1; echo "+end+" $?\n")); err != nil {
		t.Fatalf("type into the terminal: %v", err)
	}

	var seen bytes.Buffer

	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			f, err := relay.ReadFrame(session)
			if err != nil {
				return
			}

			if f.Kind != relay.KindData {
				continue
			}

			seen.Write(f.Payload)

			out := seen.String()
			if at := strings.LastIndex(out, end+" "); at >= 0 && !strings.HasPrefix(out[at+len(end)+1:], "$?") &&
				strings.Contains(out[at:], "\n") {
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Minute):
		t.Fatalf("the guest's terminal did not finish %q", command)
	}

	out := seen.String()
	from := strings.LastIndex(out, begin+"\r\n")
	at := strings.LastIndex(out, end+" ")

	if from < 0 || at < from {
		return "", "?"
	}

	status := strings.TrimSpace(strings.SplitN(out[at+len(end)+1:], "\n", 2)[0])

	return strings.TrimSpace(out[from+len(begin)+2 : at]), status
}

// tunnelPeer is the WireGuard peer and HTTP server the guests reach: a network namespace of
// its own, joined to the sandbox's by a veth, holding the listed and the unlisted outer
// addresses, WireGuard-go as wgp on both, and an HTTP server on every address it holds.
type tunnelPeerHost struct {
	ns, dir, iface, marker string
	key                    tunnelKeyPair
}

func startTunnelPeer(t *testing.T, wg string) *tunnelPeerHost {
	t.Helper()

	suffix := hex.EncodeToString([]byte(time.Now().Format("150405")))[:8]
	pr := &tunnelPeerHost{ns: "btun" + suffix, dir: t.TempDir(), iface: "wgp" + suffix[:6], key: tunnelKey(t),
		marker: "tunnel-marker-" + suffix}
	hostEnd, peerEnd := "vth"+suffix[:6], "vtp"+suffix[:6]

	run := func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
		}
	}

	t.Cleanup(func() {
		_ = exec.Command("ip", "netns", "pids", pr.ns).Run()                             //nolint:noctx // cleanup after the test's context
		if out, err := exec.Command("ip", "netns", "pids", pr.ns).Output(); err == nil { //nolint:noctx // as above
			for _, pid := range strings.Fields(string(out)) {
				_ = exec.Command("kill", "-9", pid).Run() //nolint:noctx // as above
			}
		}

		_ = exec.Command("ip", "link", "del", hostEnd).Run()                                    //nolint:noctx // as above
		if out, err := exec.Command("ip", "netns", "del", pr.ns).CombinedOutput(); err != nil { //nolint:noctx // as above
			t.Errorf("cleanup: remove the peer's namespace %s: %v: %s", pr.ns, err, out)
		}
	})

	run("ip", "netns", "add", pr.ns)
	run("ip", "link", "add", hostEnd, "type", "veth", "peer", "name", peerEnd)
	run("ip", "link", "set", peerEnd, "netns", pr.ns)
	run("ip", "addr", "add", "198.51.100.1/24", "dev", hostEnd)
	run("ip", "link", "set", hostEnd, "up")
	run("ip", "-n", pr.ns, "link", "set", "lo", "up")
	run("ip", "-n", pr.ns, "addr", "add", tunnelListed+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "addr", "add", tunnelUnlisted+"/24", "dev", peerEnd)
	run("ip", "-n", pr.ns, "link", "set", peerEnd, "up")
	run("ip", "-n", pr.ns, "route", "add", "default", "via", "198.51.100.1")

	// WHAT IT SERVES: the client, and a marker a request through the tunnel reads back.
	body, err := os.ReadFile(wg)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(pr.dir, "wireguard-go"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(pr.dir, "marker.txt"), []byte(pr.marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logFile, err := os.Create(filepath.Join(pr.dir, "requests.log"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = logFile.Close() })

	server := exec.CommandContext(context.WithoutCancel(t.Context()), "ip", "netns", "exec", pr.ns, //nolint:gosec // the test's own namespace and directory
		"python3", "-m", "http.server", "8000", "--bind", "0.0.0.0", "--directory", pr.dir)
	server.Stdout, server.Stderr = logFile, logFile

	if err := server.Start(); err != nil {
		t.Fatalf("start the peer's HTTP server: %v", err)
	}

	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})

	// WIREGUARD-GO AS THE PEER, listening on both outer addresses, the tunnel's /24 on it.
	run("ip", "netns", "exec", pr.ns, wg, pr.iface)

	sock := "/var/run/wireguard/" + pr.iface + ".sock"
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

	return pr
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
	if err != nil || !strings.Contains(string(buf[:n]), "errno=0") {
		t.Fatalf("the peer's WireGuard-go answered %q (%v)", buf[:n], err)
	}
}

// log is what the peer's HTTP server logged so far: one line a request.
func (pr *tunnelPeerHost) log(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(pr.dir, "requests.log"))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}
