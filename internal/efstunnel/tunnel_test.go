package efstunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// mountTarget is a TLS server standing in for a mount target: it requires a client
// certificate, records what each connection's carried, and echoes a line back.
type mountTarget struct {
	ln    net.Listener
	roots *x509.CertPool
	ctx   context.Context
	// answer, when set, answers each connection once its handshake is done, in place of
	// the echo.
	answer func(c net.Conn)

	mu   sync.Mutex
	seen []clientAuth
}

func newMountTarget(t *testing.T, name string) *mountTarget {
	t.Helper()

	return newMountTargetAnswering(t, name, nil)
}

// newMountTargetAnswering is a mount target that answers each connection with answer.
func newMountTargetAnswering(t *testing.T, name string, answer func(c net.Conn)) *mountTarget {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(cert)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		ClientAuth:   tls.RequireAnyClientCert,
	})
	if err != nil {
		t.Fatal(err)
	}

	m := &mountTarget{ln: ln, roots: roots, ctx: t.Context(), answer: answer}

	go m.serve()

	t.Cleanup(func() { _ = ln.Close() })

	return m
}

func (m *mountTarget) serve() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}

		go func() {
			defer func() { _ = c.Close() }()

			tc, ok := c.(*tls.Conn)
			hctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), 10*time.Second)
			defer cancel()

			if !ok || tc.HandshakeContext(hctx) != nil {
				return
			}

			peer := tc.ConnectionState().PeerCertificates
			if len(peer) == 0 {
				return
			}

			for _, e := range peer[0].Extensions {
				if e.Id.Equal(oidClientAuth) {
					var auth clientAuth
					if _, err := asn1.Unmarshal(e.Value, &auth); err == nil {
						m.mu.Lock()
						m.seen = append(m.seen, auth)
						m.mu.Unlock()
					}
				}
			}

			if m.answer != nil {
				m.answer(c)

				return
			}

			// EVERY LINE ANSWERED UNTIL THE PEER ENDS THE CONNECTION, as a mount target holds
			// its session: only the tunnel or the guest ends one.
			r := bufio.NewReader(c)

			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}

				if _, err := c.Write([]byte("echo " + line)); err != nil {
					return
				}
			}
		}()
	}
}

func (m *mountTarget) keyIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]string, 0, len(m.seen))
	for _, a := range m.seen {
		out = append(out, a.AccessKeyID)
	}

	return out
}

// testTunnel is a tunnel to m, its every dial sent to m whatever target it names, and
// every source port taken as reserved unless strict.
func testTunnel(t *testing.T, m *mountTarget, strict bool) *Tunnel {
	t.Helper()

	var d net.Dialer

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")}, WithRoots(m.roots),
		WithDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, m.ln.Addr().String())
		}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !strict {
		tun.reserved = func(net.Addr) bool { return true }
	}

	t.Cleanup(func() { _ = tun.Close() })

	return tun
}

func serve(t *testing.T, tun *Tunnel) (net.Listener, chan error) {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	served := make(chan error, 1)

	go func() { served <- tun.Serve(t.Context(), ln) }()

	return ln, served
}

// dialTest connects to addr, bounded by the test's own context and ten seconds a read.
func dialTest(t *testing.T, addr string) (net.Conn, error) {
	t.Helper()

	d := net.Dialer{Timeout: 5 * time.Second}

	c, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return nil, err
	}

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = c.Close()

		return nil, err
	}

	return c, nil
}

func roundTrip(t *testing.T, addr string) string {
	t.Helper()

	c, err := dialTest(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	if _, err := c.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatalf("no answer through the tunnel: %v", err)
	}

	return line
}

// A GUEST'S CONNECTION IS CARRIED UNDER A CERTIFICATE MADE FOR IT, from the credential the
// tunnel holds when it is made: a renewal changes the next connection's and not the last.
func TestEachConnectionIsCarriedUnderTheCredentialHeldWhenItIsMade(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)
	ln, _ := serve(t, tun)

	if got := roundTrip(t, ln.Addr().String()); got != "echo hello\n" {
		t.Fatalf("through the tunnel = %q", got)
	}

	renewed := identity()
	renewed.Credentials.AccessKeyID = "ASIARENEWEDRENEWED34"

	if err := tun.Renew(renewed); err != nil {
		t.Fatalf("Renew: %v", err)
	}

	roundTrip(t, ln.Addr().String())

	if got := m.keyIDs(); len(got) != 2 || got[0] != "ASIAEXAMPLEEXAMPLE12" || got[1] != "ASIARENEWEDRENEWED34" {
		t.Errorf("the mount target was shown key ids %v, want the first credential's then the renewed one's", got)
	}
}

// A CONNECTION FROM AN UNRESERVED PORT IS CLOSED BEFORE ANYTHING IS DIALLED: only root in
// the guest, its kernel's NFS client, binds a reserved one.
func TestAConnectionFromAnUnreservedPortIsClosedUndialled(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, true)
	ln, _ := serve(t, tun)

	c, err := dialTest(t, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("a connection from an unreserved port was answered")
	}

	_ = c.Close()

	if tun.Refused() != 1 || len(m.keyIDs()) != 0 {
		t.Errorf("refused %d and the mount target saw %d connections, want one refused and none seen",
			tun.Refused(), len(m.keyIDs()))
	}
}

// CLOSING THE TUNNEL ENDS ITS LISTENER AND EVERY CONNECTION IT CARRIES, and nothing is
// carried or renewed after.
func TestClosingTheTunnelEndsEverything(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)
	ln, served := serve(t, tun)

	open, err := dialTest(t, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()

	// CARRIED, NOT WAITING IN THE BACKLOG: a round trip through the mount target first.
	reader := bufio.NewReader(open)

	if _, err := open.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("no answer through the tunnel before its close: %v", err)
	}

	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-served:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("Serve = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return once the tunnel was closed")
	}

	// ENDED BY THE CLOSE, never by the read's own deadline.
	if _, err := reader.ReadByte(); err == nil {
		t.Error("a connection outlived its tunnel")
	} else if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Errorf("a carried connection was still open when its read gave up: %v", err)
	}

	if _, err := dialTest(t, ln.Addr().String()); err == nil {
		t.Error("the listener outlived its tunnel")
	}

	if err := tun.Renew(identity()); !errors.Is(err, ErrClosed) {
		t.Errorf("a renewal after close = %v, want ErrClosed", err)
	}
}

// A RENEWAL FOR ANOTHER ACCESS POINT, FILE SYSTEM OR REGION IS REFUSED: a tunnel is one
// owner's.
func TestARenewalForAnotherHomeIsRefused(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)

	for name, edit := range map[string]func(*Identity){
		"another access point": func(id *Identity) { id.AccessPoint = "fsap-0123456789abcdef9" },
		"another file system":  func(id *Identity) { id.FileSystem = "fs-0123456789abcdef9" },
		"another region":       func(id *Identity) { id.Region = "us-east-1" },
	} {
		id := identity()
		edit(&id)

		if err := tun.Renew(id); err == nil {
			t.Errorf("%s: renewed", name)
		}
	}
}

// A MOUNT TARGET IS VERIFIED BY ITS FILE SYSTEM'S NAME: one whose certificate names
// another is never carried to.
func TestAMountTargetNamedOtherwiseIsRefused(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, "fs-ffffffffffffffff0.efs.us-west-2.amazonaws.com")
	tun := testTunnel(t, m, false)

	if _, err := tun.Dial(t.Context()); err == nil {
		t.Fatal("a mount target named for another file system was dialled")
	}
}

// ONLY A CHAIN ENDING AT ONE OF THE ANCHORS' KEYS IS A MOUNT TARGET'S, among the node's
// own roots: two roots with Amazon's name and organisation are told apart by their keys,
// and the pinned keys are Amazon Root CA 1 to 4's.
func TestOnlyAChainToAnAmazonRootStands(t *testing.T) {
	t.Parallel()

	root := func() *x509.Certificate {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}

		spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}

		return &x509.Certificate{Subject: pkix.Name{CommonName: "Amazon Root CA 1", Organization: []string{"Amazon"}},
			RawSubjectPublicKeyInfo: spki}
	}

	amazon, impostor := root(), root()

	sum := sha256.Sum256(amazon.RawSubjectPublicKeyInfo)
	anchors := map[string]string{hex.EncodeToString(sum[:]): "Amazon Root CA 1"}

	chain := func(r *x509.Certificate) tls.ConnectionState {
		return tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{
			{Subject: pkix.Name{CommonName: "fs-1.efs.us-west-2.amazonaws.com"}}, r,
		}}}
	}

	if err := endsAt(chain(amazon), anchors); err != nil {
		t.Errorf("a chain to the anchor's key was refused: %v", err)
	}

	for name, cs := range map[string]tls.ConnectionState{
		"Amazon's names on another key": chain(impostor),
		"no chain":                      {},
	} {
		if err := endsAt(cs, anchors); err == nil {
			t.Errorf("%s stood", name)
		}
	}

	if err := endsAt(chain(impostor), amazonRootKeys); err == nil {
		t.Error("a generated key stood against Amazon's pinned roots")
	}

	if len(amazonRootKeys) != 4 {
		t.Errorf("%d Amazon roots are pinned, want Amazon Root CA 1 to 4", len(amazonRootKeys))
	}
}

// A TUNNEL RENDERS NEITHER ITS CREDENTIAL NOR ITS KEY, by any verb, by pointer or inside
// another value, nor through slog or encoding/json.
func TestATunnelNeverRendersItsCredential(t *testing.T) {
	t.Parallel()

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")})
	if err != nil {
		t.Fatal(err)
	}

	id := identity()
	secrets := []string{id.Credentials.SecretAccessKey, id.Credentials.SessionToken, tun.key.D.String()}

	var renderings []string

	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		renderings = append(renderings, fmt.Sprintf(verb, tun), fmt.Sprintf(verb, struct{ T *Tunnel }{tun}),
			fmt.Sprintf(verb, []any{tun}))
	}

	var text, js bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "t", tun)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "t", tun)

	b, err := json.Marshal(struct{ T *Tunnel }{tun})
	if err != nil {
		t.Fatal(err)
	}

	renderings = append(renderings, text.String(), js.String(), string(b), tun.String(), tun.GoString())

	for _, got := range renderings {
		for _, s := range secrets {
			if strings.Contains(got, s) {
				t.Errorf("a rendering of the tunnel leaked a secret: %s", got)
			}
		}
	}
}

// A RENEWAL'S MOUNT TARGETS ARE THE ONES THE NEXT CONNECTION IS MADE TO: a target replaced
// since the tunnel was made is dialled at its new address, and the old one is not.
func TestARetargetedTunnelDialsTheNewTargets(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())

	var (
		mu     sync.Mutex
		dialed []string
	)

	var d net.Dialer

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")}, WithRoots(m.roots),
		WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()

			return d.DialContext(ctx, network, m.ln.Addr().String())
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	if err := tun.Retarget([]netip.Addr{netip.MustParseAddr("10.2.9.9")}); err != nil {
		t.Fatalf("Retarget: %v", err)
	}

	conn, err := tun.Dial(t.Context())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	_ = conn.Close()

	mu.Lock()
	defer mu.Unlock()

	if len(dialed) != 1 || dialed[0] != "10.2.9.9:2049" {
		t.Errorf("dialled %v, want the new target alone", dialed)
	}

	for name, targets := range map[string][]netip.Addr{
		"none":        nil,
		"an ipv6 one": {netip.MustParseAddr("fd00::1")},
	} {
		if err := tun.Retarget(targets); err == nil {
			t.Errorf("a retarget to %s was taken", name)
		}
	}
}

// A CHINA REGION'S MOUNT TARGET IS NAMED UNDER ITS PARTITION'S SUFFIX.
func TestAChinaRegionsMountTargetIsNamedUnderItsSuffix(t *testing.T) {
	t.Parallel()

	id := identity()
	id.Region = "cn-north-1"

	if got := id.ServerName(); got != "fs-0123456789abcdef0.efs.cn-north-1.amazonaws.com.cn" {
		t.Errorf("ServerName in cn-north-1 = %q", got)
	}
}

// CLOSING THE TUNNEL ENDS A DIAL STILL IN FLIGHT: a detach during an outage does not wait
// for every mount target's bound.
func TestClosingTheTunnelEndsADialInFlight(t *testing.T) {
	t.Parallel()

	dialing := make(chan struct{})

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")},
		WithDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()

			return nil, ctx.Err()
		}))
	if err != nil {
		t.Fatal(err)
	}

	tun.reserved = func(net.Addr) bool { return true }

	ln := listenTest(t)

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	c, err := dialTest(t, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	select {
	case <-dialing:
	case <-time.After(5 * time.Second):
		t.Fatal("the guest's connection was never dialled onward")
	}

	closed := make(chan error, 1)

	go func() { closed <- tun.Close() }()

	select {
	case <-closed:
	case <-time.After(dialBound / 2):
		t.Fatal("Close waited on a dial in flight")
	}
}

// A GUEST GETS NO MORE THAN maxCarried CONNECTIONS CARRIED AT ONCE: the next is closed
// undialled and counted.
func TestAGuestsConnectionsAreBounded(t *testing.T) {
	t.Parallel()

	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })

	var (
		mu     sync.Mutex
		dialed int
	)

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")},
		WithDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
			mu.Lock()
			dialed++
			mu.Unlock()

			select {
			case <-hold:
			case <-ctx.Done():
			}

			return nil, errors.New("held")
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	tun.reserved = func(net.Addr) bool { return true }

	ln := listenTest(t)

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	for range maxCarried + 1 {
		c, err := dialTest(t, ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })
	}

	deadline := time.Now().Add(5 * time.Second)

	for tun.Refused() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	got := dialed
	mu.Unlock()

	if tun.Refused() != 1 || got > maxCarried {
		t.Errorf("refused %d and dialled %d of %d connections, want one refused and at most %d dialled",
			tun.Refused(), got, maxCarried+1, maxCarried)
	}
}

// A TCP PEER IS ON A RESERVED PORT ONLY BELOW 1024.
func TestOnlyAPortBelow1024IsReserved(t *testing.T) {
	t.Parallel()

	for port, want := range map[int]bool{0: false, 1: true, 1023: true, 1024: false, 40000: false} {
		if got := fromReservedPort(&net.TCPAddr{IP: net.IPv4(169, 254, 0, 2), Port: port}); got != want {
			t.Errorf("port %d reserved = %v, want %v", port, got, want)
		}
	}

	if fromReservedPort(&net.UDPAddr{Port: 700}) {
		t.Error("a UDP peer is reserved")
	}
}
