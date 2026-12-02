package efstunnel

import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Port is NFS's, on a mount target and on the tunnel's listener.
const Port = 2049

const (
	// dialBound is how long one mount target is given to connect and complete TLS.
	dialBound = 10 * time.Second
	// reservedPorts is where a source port must be: the guest's kernel NFS client binds a
	// reserved one (resvport), and only root in the guest can.
	reservedPorts = 1024
)

// amazonRoots are the roots a mount target's chain must end at, as efs-utils' bundle holds
// (Amazon Root CA 1 to 4): verified through the node's own pool, then held to these.
var amazonRoots = []string{"Amazon Root CA 1", "Amazon Root CA 2", "Amazon Root CA 3", "Amazon Root CA 4"}

// ErrClosed is a tunnel's answer once it is closed.
var ErrClosed = errors.New("efstunnel: the tunnel is closed")

// Tunnel carries one workspace's NFS to its owner's access point: every connection its
// listener accepts from a reserved port is carried over TLS to a mount target under a
// certificate made for that connection from the credential it holds now.
type Tunnel struct {
	key     *rsa.PrivateKey
	targets []netip.Addr
	roots   *x509.CertPool
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	now     func() time.Time
	// reserved says a guest's connection came from a reserved port; a test, unable to bind
	// one unprivileged, replaces it.
	reserved func(net.Addr) bool
	// noAccessPoint makes every certificate name no access point: the live test's, to show
	// the file system refuses one. A tunnel never sets it.
	noAccessPoint bool

	mu     sync.Mutex
	id     Identity
	closed bool
	ln     net.Listener
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
	// refused counts connections from an unreserved port, closed before anything was
	// dialled.
	refused int
}

// Option changes how a tunnel dials, for tests and for the node's own network namespace.
type Option func(*Tunnel)

// WithRoots verifies mount targets against roots in place of the node's system pool.
func WithRoots(roots *x509.CertPool) Option { return func(t *Tunnel) { t.roots = roots } }

// WithDialer dials mount targets with dial.
func WithDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error)) Option {
	return func(t *Tunnel) { t.dial = dial }
}

// WithClock makes certificates at the instants now answers.
func WithClock(now func() time.Time) Option { return func(t *Tunnel) { t.now = now } }

// New is a tunnel for id to targets, its key made now and held in memory only.
func New(id Identity, targets []netip.Addr, opts ...Option) (*Tunnel, error) {
	if err := id.Check(); err != nil {
		return nil, err
	}

	if len(targets) == 0 {
		return nil, errors.New("efstunnel: no mount target")
	}

	for _, a := range targets {
		if !a.Is4() {
			return nil, fmt.Errorf("efstunnel: mount target %s is not an IPv4 address", a)
		}
	}

	key, err := NewKey()
	if err != nil {
		return nil, err
	}

	d := &net.Dialer{}
	t := &Tunnel{key: key, targets: slices.Clone(targets), dial: d.DialContext, now: time.Now, id: id,
		reserved: fromReservedPort, conns: map[net.Conn]struct{}{}}

	for _, o := range opts {
		o(t)
	}

	return t, nil
}

// Renew replaces the credential the next connection is made under; the identity must be
// the same file system and access point, in the same region. A connection already carried
// keeps the session it began.
func (t *Tunnel) Renew(id Identity) error {
	if err := id.Check(); err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}

	if id.FileSystem != t.id.FileSystem || id.AccessPoint != t.id.AccessPoint || id.Region != t.id.Region {
		return fmt.Errorf("efstunnel: a renewal for %s's %s is not this tunnel's, %s's %s", id.FileSystem,
			id.AccessPoint, t.id.FileSystem, t.id.AccessPoint)
	}

	t.id = id

	return nil
}

// Serve carries every connection ln accepts until ln fails, ctx ends or the tunnel is
// closed; it owns ln and closes it, and ctx's end closes the tunnel.
func (t *Tunnel) Serve(ctx context.Context, ln net.Listener) error {
	t.mu.Lock()
	if t.closed || t.ln != nil {
		t.mu.Unlock()
		_ = ln.Close()

		if t.closed {
			return ErrClosed
		}

		return errors.New("efstunnel: the tunnel is already serving")
	}

	t.ln = ln
	t.mu.Unlock()

	stop := context.AfterFunc(ctx, func() { _ = t.Close() })
	defer stop()

	for {
		c, err := ln.Accept()
		if err != nil {
			t.mu.Lock()
			closed := t.closed
			t.mu.Unlock()

			if closed {
				return ErrClosed
			}

			return fmt.Errorf("efstunnel: accept: %w", err)
		}

		if !t.reserved(c.RemoteAddr()) {
			t.mu.Lock()
			t.refused++
			t.mu.Unlock()
			_ = c.Close()

			continue
		}

		if !t.track(c) {
			_ = c.Close()

			return ErrClosed
		}

		go t.carry(ctx, c)
	}
}

// Refused is how many connections came from an unreserved port and were closed.
func (t *Tunnel) Refused() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.refused
}

// Close stops the listener and every connection, and returns once each is done. Nothing
// is carried after it: it is the home's revocation on this node.
func (t *Tunnel) Close() error {
	t.mu.Lock()
	t.closed = true
	ln := t.ln
	conns := make([]net.Conn, 0, len(t.conns))

	for c := range t.conns {
		conns = append(conns, c)
	}
	t.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}

	for _, c := range conns {
		_ = c.Close()
	}

	t.wg.Wait()

	return nil
}

func (t *Tunnel) track(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return false
	}

	t.conns[c] = struct{}{}
	t.wg.Add(1)

	return true
}

func (t *Tunnel) untrack(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// carry dials a mount target for guest and copies both ways until either side ends.
func (t *Tunnel) carry(ctx context.Context, guest net.Conn) {
	defer t.wg.Done()
	defer t.untrack(guest)
	defer func() { _ = guest.Close() }()

	upstream, err := t.Dial(ctx)
	if err != nil {
		return
	}

	if !t.track(upstream) {
		_ = upstream.Close()

		return
	}

	defer t.wg.Done()
	defer t.untrack(upstream)
	defer func() { _ = upstream.Close() }()

	done := make(chan struct{}, 2)

	// EITHER SIDE'S END ENDS BOTH; a copy's error is only how its side ended.
	go func() {
		_, _ = io.Copy(upstream, guest) //nolint:errcheck // the end of a side, not a failure to report
		_ = upstream.Close()
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(guest, upstream) //nolint:errcheck // the end of a side, not a failure to report
		_ = guest.Close()
		done <- struct{}{}
	}()

	<-done
	<-done
}

// Dial is one TLS connection to a mount target under a certificate made now from the
// credential the tunnel holds, trying each target in turn.
func (t *Tunnel) Dial(ctx context.Context) (*tls.Conn, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()

		return nil, ErrClosed
	}

	id := t.id
	t.mu.Unlock()

	der, err := certificate(t.key, id, t.now(), !t.noAccessPoint)
	if err != nil {
		return nil, err
	}

	conf := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ServerName:   id.ServerName(),
		RootCAs:      t.roots,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: t.key}},
		// THE CHAIN, ONCE VERIFIED, ENDS AT ONE OF AMAZON'S ROOTS: a name another
		// authority in the node's pool vouched for is not a mount target's.
		VerifyConnection: func(cs tls.ConnectionState) error { return endsAtAmazon(cs, t.roots != nil) },
	}

	var errs []error

	for _, target := range t.targets {
		conn, err := t.dialOne(ctx, target, conf)
		if err == nil {
			return conn, nil
		}

		errs = append(errs, err)
	}

	return nil, fmt.Errorf("efstunnel: no mount target answered: %w", errors.Join(errs...))
}

func (t *Tunnel) dialOne(ctx context.Context, target netip.Addr, conf *tls.Config) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialBound)
	defer cancel()

	raw, err := t.dial(ctx, "tcp", net.JoinHostPort(target.String(), strconv.Itoa(Port)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}

	conn := tls.Client(raw, conf)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()

		return nil, fmt.Errorf("%s: TLS: %w", target, err)
	}

	return conn, nil
}

// endsAtAmazon refuses a verified chain whose root is not one of Amazon's. With roots of a
// test's own (own), any verified chain stands.
func endsAtAmazon(cs tls.ConnectionState, own bool) error {
	if own {
		return nil
	}

	for _, chain := range cs.VerifiedChains {
		if len(chain) == 0 {
			continue
		}

		root := chain[len(chain)-1]
		if slices.Contains(amazonRoots, root.Subject.CommonName) && slices.Contains(root.Subject.Organization,
			"Amazon") {
			return nil
		}
	}

	return errors.New("efstunnel: the mount target's certificate does not chain to an Amazon root")
}

// fromReservedPort says addr is a TCP peer on a reserved port.
func fromReservedPort(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)

	return ok && tcp.Port > 0 && tcp.Port < reservedPorts
}
