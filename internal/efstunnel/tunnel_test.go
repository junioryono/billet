package efstunnel

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"math/big"
	"net"
	"net/netip"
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

	mu   sync.Mutex
	seen []clientAuth
}

func newMountTarget(t *testing.T, name string) *mountTarget {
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

	m := &mountTarget{ln: ln, roots: roots, ctx: t.Context()}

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

			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil {
				return
			}

			_, _ = c.Write([]byte("echo " + line)) //nolint:errcheck // the client's read is the assertion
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

	if _, err := open.Read(make([]byte, 1)); err == nil {
		t.Error("a connection outlived its tunnel")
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

// ONLY A CHAIN ENDING AT ONE OF AMAZON'S ROOTS IS A MOUNT TARGET'S, among the node's own
// roots.
func TestOnlyAChainToAnAmazonRootStands(t *testing.T) {
	t.Parallel()

	chain := func(cn, org string) tls.ConnectionState {
		return tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{
			{Subject: pkix.Name{CommonName: "fs-1.efs.us-west-2.amazonaws.com"}},
			{Subject: pkix.Name{CommonName: cn, Organization: []string{org}}},
		}}}
	}

	if err := endsAtAmazon(chain("Amazon Root CA 1", "Amazon"), false); err != nil {
		t.Errorf("a chain to Amazon Root CA 1 was refused: %v", err)
	}

	for name, cs := range map[string]tls.ConnectionState{
		"another authority":          chain("Some Root CA", "Someone"),
		"Amazon's name, another org": chain("Amazon Root CA 1", "Someone"),
		"no chain":                   {},
	} {
		if err := endsAtAmazon(cs, false); err == nil {
			t.Errorf("%s stood", name)
		}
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
