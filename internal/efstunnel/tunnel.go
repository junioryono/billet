package efstunnel

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

// amazonRootKeys are the roots a mount target's chain must end at, as efs-utils' bundle
// holds (Amazon Root CA 1 to 4), by the SHA-256 of each one's SubjectPublicKeyInfo: the
// chain is verified through the node's own pool, then its root held to these keys, never
// to a name another authority could also carry. Read 2026-12-02 from Ubuntu 24.04's
// ca-certificates 20261130ubuntu0.24.04.1 and macOS's system roots, which agree.
var amazonRootKeys = map[string]string{
	"fbe3018031f9586bcbf41727e417b7d1c45c2f47f93be372a17b96b50757d5a2": "Amazon Root CA 1",
	"7f4296fc5b6a4e3b35d3c369623e364ab1af381d8fa7121533c9d6c633ea2461": "Amazon Root CA 2",
	"36abc32656acfc645c61b71613c4bf21c787f5cabbee48348d58597803d7abc9": "Amazon Root CA 3",
	"f7ecded5c66047d28ed6466b543c40e0743abe81d109254dcf845d4c2c7853c5": "Amazon Root CA 4",
}

// maxCarried bounds the guest's connections a tunnel carries at once: its kernel NFS
// client holds one, and a guest that opens more is given no more of the node's
// descriptors and mount-target handshakes than this.
const maxCarried = 16

// ErrClosed is a tunnel's answer once it is closed.
var ErrClosed = errors.New("efstunnel: the tunnel is closed")

// Tunnel carries one workspace's NFS to its owner's access point: every connection its
// listener accepts from a reserved port is carried over TLS to a mount target under a
// certificate made for that connection from the credential it holds now.
type Tunnel struct {
	key   *rsa.PrivateKey
	roots *x509.CertPool
	// anchors are the root keys a verified chain must end at: Amazon's, or, with roots of
	// a test's own, any.
	anchors map[string]string
	// done is closed when the tunnel is, which ends every dial it is making.
	done     chan struct{}
	doneOnce sync.Once
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	now      func() time.Time
	// reserved says a guest's connection came from a reserved port; a test, unable to bind
	// one unprivileged, replaces it.
	reserved func(net.Addr) bool
	// noAccessPoint makes every certificate name no access point: the live test's, to show
	// the file system refuses one. A tunnel never sets it.
	noAccessPoint bool
	// dialBound is how long one mount target is given to connect and complete TLS, and
	// probeBound how long a whole probe is: the package's, which a test shortens.
	dialBound  time.Duration
	probeBound time.Duration

	mu      sync.Mutex
	id      Identity
	targets []netip.Addr
	closed  bool
	// carrying counts the guest's connections being carried, held to maxCarried.
	carrying int
	ln       net.Listener
	// conns are the connections carried, each by the listener that admitted it and with
	// what ends the dial it makes.
	conns map[net.Conn]carried
	wg    sync.WaitGroup
	// refused counts connections from an unreserved port, closed before anything was
	// dialled.
	refused int
}

// Option changes how a tunnel dials, for tests and for the node's own network namespace.
type Option func(*Tunnel)

// WithRoots verifies mount targets against roots in place of the node's system pool, any
// chain to them standing.
func WithRoots(roots *x509.CertPool) Option {
	return func(t *Tunnel) { t.roots, t.anchors = roots, nil }
}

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
		reserved: fromReservedPort, conns: map[net.Conn]carried{}, anchors: amazonRootKeys, done: make(chan struct{}),
		dialBound: dialBound, probeBound: probeBound}

	for _, o := range opts {
		o(t)
	}

	return t, nil
}

// Retarget replaces the mount targets the next connection is made to, as a renewal names
// them now: a mount target replaced since the tunnel was made has another address.
func (t *Tunnel) Retarget(targets []netip.Addr) error {
	if len(targets) == 0 {
		return errors.New("efstunnel: no mount target")
	}

	for _, a := range targets {
		if !a.Is4() {
			return fmt.Errorf("efstunnel: mount target %s is not an IPv4 address", a)
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}

	t.targets = slices.Clone(targets)

	return nil
}

// Targets are the mount targets the next connection is made to, in the order tried.
func (t *Tunnel) Targets() []netip.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()

	return slices.Clone(t.targets)
}

func (t *Tunnel) redacted() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return "efstunnel.Tunnel{" + t.id.FileSystem + " " + t.id.AccessPoint + " [credential and key redacted]}"
}

// String covers %v and %s: a tunnel holds a credential and a private key, and renders
// neither.
func (t *Tunnel) String() string { return t.redacted() }

// GoString covers %#v.
func (t *Tunnel) GoString() string { return t.redacted() }

// Format catches every other verb.
func (t *Tunnel) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, t.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the credential or the key.
func (t *Tunnel) MarshalJSON() ([]byte, error) { return json.Marshal(t.redacted()) }

// LogValue is the slog-safe rendering.
func (t *Tunnel) LogValue() slog.Value { return slog.StringValue(t.redacted()) }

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

// errReplaced is a listener another took the place of: the tunnel carries the newer one's
// connections, and this one's loop ends quietly.
var errReplaced = errors.New("efstunnel: the listener was replaced by another")

// acceptBackoff bounds the pause before a failed accept is asked again: one the kernel
// refused for a moment (a process out of descriptors) is retried, never the tunnel's end.
const (
	acceptBackoffFirst = 5 * time.Millisecond
	acceptBackoffMost  = time.Second
)

// AccessKeyID is the access key id of the credential the next connection is made under:
// the one part of it that is no secret, which says which credential the tunnel holds.
func (t *Tunnel) AccessKeyID() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.id.Credentials.AccessKeyID
}

// Serve carries every connection ln accepts until the tunnel is closed, ctx ends, ln is
// closed by another, or another listener takes its place; it owns ln and closes it, and
// ctx's end closes the tunnel.
func (t *Tunnel) Serve(ctx context.Context, ln net.Listener) error {
	if err := t.claim(ln); err != nil {
		return err
	}

	stop := context.AfterFunc(ctx, func() { _ = t.Close() })
	defer stop()

	return t.accept(ctx, ln)
}

// Carry takes ln as the listener the tunnel carries, at once, closing any it carried
// before, and carries what it accepts in the background, as Serve does: it answers once
// ln is the tunnel's, or ErrClosed, ln closed, when the tunnel is. A guest's VMM restored
// afresh, in a namespace of its own, hands its tunnel the new namespace's listener, and
// the old one, whose guest is gone, is let go.
func (t *Tunnel) Carry(ctx context.Context, ln net.Listener) error {
	if err := t.claim(ln); err != nil {
		return err
	}

	go func() {
		stop := context.AfterFunc(ctx, func() { _ = t.Close() })
		defer stop()

		// WHY ITS LISTENER ENDED HAS NOBODY TO HEAR IT: the tunnel then holds none, and the
		// next Carry is taken.
		_ = t.accept(ctx, ln) //nolint:errcheck // the background loop's ending goes nowhere
	}()

	return nil
}

// claim makes ln the listener the tunnel carries, closing the one it carried; a closed
// tunnel refuses it, closed.
func (t *Tunnel) claim(ln net.Listener) error {
	t.mu.Lock()

	if t.closed {
		t.mu.Unlock()
		_ = ln.Close()

		return ErrClosed
	}

	old := t.ln
	t.ln = ln

	// WHAT ANY OTHER LISTENER ADMITTED GOES WITH IT, one replaced now or one lost before:
	// its guest is gone, and its connections and their dials would hold the places the new
	// one's guest is given.
	retired := t.retireLocked(ln)
	t.mu.Unlock()

	if old != nil && old != ln {
		_ = old.Close()
	}

	retire(retired)

	return nil
}

// carried is what a carried connection holds: the listener that admitted it, and what ends
// the dial its guest's connection makes.
type carried struct {
	ln     net.Listener
	cancel context.CancelFunc
}

// retiredConn is a connection to end, and what ends its dial.
type retiredConn struct {
	conn   net.Conn
	cancel context.CancelFunc
}

// retireLocked is every connection a listener other than keep admitted, under t.mu.
func (t *Tunnel) retireLocked(keep net.Listener) []retiredConn {
	var out []retiredConn

	for c, by := range t.conns {
		if by.ln != keep {
			out = append(out, retiredConn{conn: c, cancel: by.cancel})
		}
	}

	return out
}

// retire ends what retireLocked chose: each dial, then each connection.
func retire(rs []retiredConn) {
	for _, r := range rs {
		if r.cancel != nil {
			r.cancel()
		}

		_ = r.conn.Close()
	}
}

// Idle says the tunnel carries no listener and no connection: one made and never served,
// or whose listener was lost with everything it admitted, reaches no guest.
func (t *Tunnel) Idle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.ln == nil && len(t.conns) == 0
}

// Carrying says ln is the listener the tunnel carries now, and the tunnel is open: one
// another closed under it, or replaced, is not.
func (t *Tunnel) Carrying(ln net.Listener) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return ln != nil && !t.closed && t.ln == ln
}

// accept carries ln's connections while ln is the tunnel's.
func (t *Tunnel) accept(ctx context.Context, ln net.Listener) error {
	backoff := acceptBackoffFirst

	for {
		c, err := ln.Accept()
		if err != nil {
			t.mu.Lock()
			closed, current := t.closed, t.ln == ln
			// A LISTENER CLOSED UNDER THE TUNNEL BY ANOTHER is gone, and the tunnel holds
			// none, nor what it admitted: the next Carry is taken.
			gone := current && errors.Is(err, net.ErrClosed)

			var retired []retiredConn

			if gone {
				t.ln = nil
				retired = t.retireLocked(nil)
			}
			t.mu.Unlock()

			retire(retired)

			switch {
			case closed:
				return ErrClosed
			case !current:
				return errReplaced
			case gone:
				return fmt.Errorf("efstunnel: accept: %w", err)
			}

			// A REFUSAL OF THE MOMENT IS ASKED AGAIN: the guest's mount waits on it.
			wait := time.NewTimer(backoff)

			select {
			case <-wait.C:
			case <-ctx.Done():
				wait.Stop()

				return ctx.Err()
			}

			backoff = min(2*backoff, acceptBackoffMost)

			continue
		}

		backoff = acceptBackoffFirst

		if !t.reserved(c.RemoteAddr()) {
			t.mu.Lock()
			t.refused++
			t.mu.Unlock()
			_ = c.Close()

			continue
		}

		if !t.admit() {
			_ = c.Close()

			continue
		}

		dial, cancel := context.WithCancel(ctx)

		if !t.track(c, ln, cancel) {
			cancel()
			t.release()
			_ = c.Close()

			if t.Carrying(ln) {
				continue
			}

			return errReplaced
		}

		go t.carry(dial, cancel, c, ln)
	}
}

// Refused is how many connections were closed before anything was dialled: from an
// unreserved port, or past maxCarried.
func (t *Tunnel) Refused() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.refused
}

// admit takes one of the maxCarried places for a guest's connection, or says there is none.
func (t *Tunnel) admit() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.carrying >= maxCarried {
		t.refused++

		return false
	}

	t.carrying++

	return true
}

func (t *Tunnel) release() {
	t.mu.Lock()
	t.carrying--
	t.mu.Unlock()
}

// Close stops the listener and every connection, a dial in flight among them, and returns
// once each is done. Nothing is carried after it: it is the home's revocation on this node.
func (t *Tunnel) Close() error {
	t.doneOnce.Do(func() { close(t.done) })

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

// track records c as carried for ln, its dial ended by cancel, refusing once the tunnel is
// closed or ln is no longer the listener it carries.
func (t *Tunnel) track(c net.Conn, ln net.Listener, cancel context.CancelFunc) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed || t.ln != ln {
		return false
	}

	t.conns[c] = carried{ln: ln, cancel: cancel}
	t.wg.Add(1)

	return true
}

func (t *Tunnel) untrack(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// carry dials a mount target for guest and copies both ways until either side ends; the
// tunnel's close ends a dial still in flight.
func (t *Tunnel) carry(ctx context.Context, cancel context.CancelFunc, guest net.Conn, ln net.Listener) {
	defer t.wg.Done()
	defer t.release()
	defer t.untrack(guest)
	defer func() { _ = guest.Close() }()
	defer cancel()

	go func() {
		select {
		case <-t.done:
			cancel()
		case <-ctx.Done():
		}
	}()

	upstream, err := t.Dial(ctx)
	if err != nil {
		return
	}

	if !t.track(upstream, ln, cancel) {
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

	id, targets := t.id, slices.Clone(t.targets)
	t.mu.Unlock()

	conf, err := t.clientConfig(id)
	if err != nil {
		return nil, err
	}

	var errs []error

	for _, target := range targets {
		conn, err := t.dialOne(ctx, target, conf)
		if err == nil {
			return conn, nil
		}

		errs = append(errs, err)
	}

	return nil, fmt.Errorf("efstunnel: no mount target answered: %w", errors.Join(errs...))
}

// clientConfig is the TLS a connection to a mount target is made with, a guest's or a
// probe's: a client certificate made now under the credential id names.
func (t *Tunnel) clientConfig(id Identity) (*tls.Config, error) {
	der, err := certificate(t.key, id, t.now(), !t.noAccessPoint)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ServerName:   id.ServerName(),
		RootCAs:      t.roots,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: t.key}},
		// THE CHAIN, ONCE VERIFIED, ENDS AT ONE OF AMAZON'S ROOTS: a name another
		// authority in the node's pool vouched for is not a mount target's.
		VerifyConnection: func(cs tls.ConnectionState) error { return endsAt(cs, t.anchors) },
	}, nil
}

func (t *Tunnel) dialOne(ctx context.Context, target netip.Addr, conf *tls.Config) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, t.dialBound)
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

// endsAt refuses a verified chain whose root's key is not one of anchors, by the SHA-256
// of its SubjectPublicKeyInfo. Nil anchors, a test's own roots, let any verified chain
// stand.
func endsAt(cs tls.ConnectionState, anchors map[string]string) error {
	if anchors == nil {
		return nil
	}

	for _, chain := range cs.VerifiedChains {
		if len(chain) == 0 {
			continue
		}

		sum := sha256.Sum256(chain[len(chain)-1].RawSubjectPublicKeyInfo)
		if _, ok := anchors[hex.EncodeToString(sum[:])]; ok {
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
