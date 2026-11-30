package workspacenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

var guestMAC = net.HardwareAddr{0x02, 0, 0, 0, 0x00, 0x07}

func aLease() Lease {
	return Lease{
		MAC: guestMAC, Address: netip.MustParseAddr("172.31.0.57"),
		Gateway: netip.MustParsePrefix("172.31.0.1/24"), Duration: time.Hour,
	}
}

// request is a DHCP request written byte by byte from RFC 2131, not by this package's
// encoder, so a defect the two shared could not pass both.
func request(kind byte, mac net.HardwareAddr, ciaddr netip.Addr, opts ...[]byte) []byte {
	var header [236]byte

	header[0], header[1], header[2] = 1, 1, 6
	binary.BigEndian.PutUint32(header[4:8], 0xdeadbeef)
	binary.BigEndian.PutUint16(header[10:12], 0x8000)

	if ciaddr.IsValid() {
		a := ciaddr.As4()
		copy(header[12:16], a[:])
	}

	copy(header[28:], mac)

	b := append(header[:], 99, 130, 83, 99, 53, 1, kind)

	for _, o := range opts {
		b = append(b, o...)
	}

	return append(b, 255)
}

func option(code byte, value ...byte) []byte { return append([]byte{code, byte(len(value))}, value...) }

// replyOption finds an option in a reply's bytes, read by hand.
func replyOption(t *testing.T, b []byte, code byte) []byte {
	t.Helper()

	if len(b) < 240 || !bytes.Equal(b[236:240], []byte{99, 130, 83, 99}) {
		t.Fatalf("a reply without the cookie: % x", b)
	}

	for o := b[240:]; len(o) > 0 && o[0] != 255; {
		if o[0] == 0 {
			o = o[1:]

			continue
		}

		if o[0] == code {
			return o[2 : 2+int(o[1])]
		}

		o = o[2+int(o[1]):]
	}

	return nil
}

// THE GUEST IS GRANTED ITS GOLDEN'S ADDRESS, renewing or discovering, by the gateway it
// renews with, with the gateway as its router and resolver; a renewal is answered at the
// address it holds, a discovery by broadcast.
func TestTheGuestIsGrantedItsGoldensAddress(t *testing.T) {
	t.Parallel()

	l := aLease()
	broadcast := netip.MustParseAddrPort("255.255.255.255:68")

	for _, tc := range []struct {
		name string
		req  []byte
		kind byte
		to   netip.AddrPort
	}{
		{"a renewal", request(dhcpRequest, guestMAC, l.Address), dhcpAck, netip.MustParseAddrPort("172.31.0.57:68")},
		{"a rebinding naming the server", request(dhcpRequest, guestMAC, l.Address, option(54, 172, 31, 0, 1)), dhcpAck,
			netip.MustParseAddrPort("172.31.0.57:68")},
		{"a discovery", request(dhcpDiscover, guestMAC, netip.Addr{}), dhcpOffer, broadcast},
		{"a selection", request(dhcpRequest, guestMAC, netip.Addr{}, option(50, 172, 31, 0, 57),
			option(54, 172, 31, 0, 1)), dhcpAck, broadcast},
	} {
		req, err := parseMessage(tc.req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		reply, to, ok := l.reply(req)
		if !ok {
			t.Fatalf("%s: not answered", tc.name)
		}

		if to != tc.to {
			t.Errorf("%s: sent to %s, want %s", tc.name, to, tc.to)
		}

		b := reply.encode()

		if b[0] != 2 || binary.BigEndian.Uint32(b[4:8]) != 0xdeadbeef || !bytes.Equal(b[28:34], guestMAC) {
			t.Errorf("%s: the reply is not to this request: % x", tc.name, b[:44])
		}

		if got := netip.AddrFrom4([4]byte(b[16:20])); got != l.Address {
			t.Errorf("%s: offered %s, want %s", tc.name, got, l.Address)
		}

		for code, want := range map[byte][]byte{
			53: {tc.kind}, 54: {172, 31, 0, 1}, 3: {172, 31, 0, 1}, 6: {172, 31, 0, 1},
			1: {255, 255, 255, 0}, 51: {0, 0, 0x0e, 0x10}, 58: {0, 0, 0x07, 0x08}, 59: {0, 0, 0x0c, 0x4e},
		} {
			if got := replyOption(t, b, code); !bytes.Equal(got, want) {
				t.Errorf("%s: option %d is % x, want % x", tc.name, code, got, want)
			}
		}
	}
}

// THE CLIENT'S IDENTIFIER IS ECHOED (RFC 6842), granted or refused, and a request that
// sends none is answered with none: the guest's networkd sends one keyed on its MAC.
func TestTheClientsIdentifierIsEchoed(t *testing.T) {
	t.Parallel()

	l := aLease()
	id := append([]byte{1}, guestMAC...)

	for name, raw := range map[string][]byte{
		"granted": request(dhcpRequest, guestMAC, l.Address, option(61, id...)),
		"refused": request(dhcpRequest, guestMAC, netip.MustParseAddr("172.31.0.99"), option(61, id...)),
	} {
		req, err := parseMessage(raw)
		if err != nil {
			t.Fatal(err)
		}

		reply, _, ok := l.reply(req)
		if !ok {
			t.Fatalf("%s: not answered", name)
		}

		if got := replyOption(t, reply.encode(), 61); !bytes.Equal(got, id) {
			t.Errorf("%s: the reply's client identifier is % x, want % x", name, got, id)
		}
	}

	req, err := parseMessage(request(dhcpRequest, guestMAC, l.Address))
	if err != nil {
		t.Fatal(err)
	}

	if reply, _, _ := l.reply(req); replyOption(t, reply.encode(), 61) != nil {
		t.Error("a request with no client identifier was answered with one")
	}
}

// ANY OTHER ADDRESS IS REFUSED, BY BROADCAST, so the guest discovers and is offered its
// own; another guest's request, another server's, and what changes nothing are not
// answered at all.
func TestOnlyTheGuestsOwnAddressIsGranted(t *testing.T) {
	t.Parallel()

	l := aLease()

	req, err := parseMessage(request(dhcpRequest, guestMAC, netip.MustParseAddr("172.31.0.99")))
	if err != nil {
		t.Fatal(err)
	}

	reply, to, ok := l.reply(req)
	if !ok || to != netip.MustParseAddrPort("255.255.255.255:68") {
		t.Fatalf("a request for another address: answered %v to %s", ok, to)
	}

	b := reply.encode()
	if got := replyOption(t, b, 53); !bytes.Equal(got, []byte{dhcpNak}) {
		t.Errorf("a request for another address is answered with type % x, want a NAK", got)
	}

	if !netip.AddrFrom4([4]byte(b[16:20])).IsUnspecified() || replyOption(t, b, 51) != nil {
		t.Errorf("a NAK offers something: % x", b)
	}

	for name, raw := range map[string][]byte{
		"another guest":  request(dhcpRequest, net.HardwareAddr{2, 0, 0, 0, 0, 8}, l.Address),
		"another server": request(dhcpRequest, guestMAC, l.Address, option(54, 172, 31, 0, 2)),
		"a release":      request(7, guestMAC, l.Address),
		"a decline":      request(4, guestMAC, netip.Addr{}),
		"an inform":      request(8, guestMAC, l.Address),
		"a reply, not a request": func() []byte {
			b := request(dhcpRequest, guestMAC, l.Address)
			b[0] = 2

			return b
		}(),
	} {
		req, err := parseMessage(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if _, _, ok := l.reply(req); ok {
			t.Errorf("%s was answered", name)
		}
	}
}

// A REQUEST'S CLIENT ADDRESS IS BELIEVED ONLY WHEN IT IS THE LEASE'S: one naming another
// address is refused however it asks, and nothing is ever sent where the guest aimed it.
func TestNoReplyGoesWhereTheGuestAimsIt(t *testing.T) {
	t.Parallel()

	l := aLease()
	elsewhere := netip.MustParseAddr("10.9.9.9")

	req, err := parseMessage(request(dhcpRequest, guestMAC, elsewhere, option(50, 172, 31, 0, 57)))
	if err != nil {
		t.Fatal(err)
	}

	reply, to, ok := l.reply(req)
	if !ok || to != netip.MustParseAddrPort("255.255.255.255:68") ||
		!bytes.Equal(replyOption(t, reply.encode(), 53), []byte{dhcpNak}) {
		t.Errorf("a request for the lease from another client address was answered %v, to %s, type % x; want a "+
			"broadcast NAK", ok, to, replyOption(t, reply.encode(), 53))
	}

	req, err = parseMessage(request(dhcpDiscover, guestMAC, elsewhere))
	if err != nil {
		t.Fatal(err)
	}

	reply, to, ok = l.reply(req)

	b := reply.encode()
	if !ok || to != netip.MustParseAddrPort("255.255.255.255:68") || !netip.AddrFrom4([4]byte(b[12:16])).IsUnspecified() {
		t.Errorf("a discovery naming another client address was answered %v, to %s, ciaddr % x; want a broadcast "+
			"naming none", ok, to, b[12:16])
	}
}

// failingConn is a socket whose reads fail, not by being closed, and which says whether
// it was closed after.
type failingConn struct {
	fakeConn
	closedAfter bool
}

func (c *failingConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, errors.New("recvfrom: no buffer space available")
}

func (c *failingConn) Close() error {
	c.closedAfter = true

	return nil
}

// A READ THAT FAILS ENDS SERVING AND CLOSES THE SOCKET, which is in the namespace and would
// otherwise keep it alive past its workspace.
func TestAFailedReadClosesTheSocket(t *testing.T) {
	t.Parallel()

	c := &failingConn{fakeConn: fakeConn{closed: make(chan struct{})}}

	err := ServeDHCP(t.Context(), c, aLease(), slog.Default())
	if err == nil || !strings.Contains(err.Error(), "read the guest's DHCP") {
		t.Fatalf("ServeDHCP = %v, want the read's failure", err)
	}

	if !c.closedAfter {
		t.Error("the socket of a failed read was left open")
	}
}

// A MALFORMED MESSAGE IS NOT READ IN PART: cut short, overlong, without its cookie, or
// without an end, it is not a message this answers.
func TestAMalformedMessageIsNotRead(t *testing.T) {
	t.Parallel()

	whole := request(dhcpRequest, guestMAC, aLease().Address, option(50, 172, 31, 0, 57))

	for name, raw := range map[string][]byte{
		"empty":           nil,
		"only the header": whole[:236],
		"no cookie":       append(append([]byte{}, whole[:236]...), 1, 2, 3, 4, 255),
		"no end":          whole[:len(whole)-1],
		"an option cut":   append(append([]byte{}, whole[:240]...), 50, 4, 172),
		"longer than any": append(append([]byte{}, whole...), make([]byte, 1500)...),
	} {
		if _, err := parseMessage(raw); !errors.Is(err, errNotDHCP) {
			t.Errorf("%s: read as %v", name, err)
		}
	}
}

// fakeConn is a packet conn a test writes requests into and reads replies out of.
type fakeConn struct {
	in     chan []byte
	mu     sync.Mutex
	out    []sent
	closed chan struct{}
	once   sync.Once
}

type sent struct {
	b  []byte
	to string
}

func newFakeConn() *fakeConn { return &fakeConn{in: make(chan []byte, 8), closed: make(chan struct{})} }

func (c *fakeConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case p := <-c.in:
		return copy(b, p), &net.UDPAddr{IP: net.IPv4zero, Port: 68}, nil
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *fakeConn) WriteTo(b []byte, to net.Addr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.out = append(c.out, sent{b: bytes.Clone(b), to: to.String()})

	return len(b), nil
}

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return nil
}

func (c *fakeConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *fakeConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }

func (c *fakeConn) sentCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.out)
}

func (c *fakeConn) sentAt(i int) sent {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.out[i]
}

// SERVING ANSWERS WHAT IT SHOULD AND SKIPS THE REST, and stops when told: a malformed
// datagram ahead of a renewal does not stop the renewal being answered.
func TestServingAnswersARenewalPastWhatItSkips(t *testing.T) {
	t.Parallel()

	conn := newFakeConn()
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)

	go func() { done <- ServeDHCP(ctx, conn, aLease(), slog.Default()) }()

	conn.in <- []byte("not dhcp")
	conn.in <- request(dhcpRequest, net.HardwareAddr{2, 0, 0, 0, 0, 8}, aLease().Address)
	conn.in <- request(dhcpRequest, guestMAC, aLease().Address)

	deadline := time.After(5 * time.Second)

	for conn.sentCount() == 0 {
		select {
		case err := <-done:
			t.Fatalf("serving stopped: %v", err)
		case <-deadline:
			t.Fatal("no reply within 5s")
		case <-time.After(time.Millisecond):
		}
	}

	cancel()

	if err := <-done; err != nil {
		t.Fatalf("serving ended with %v, want nil once told to stop", err)
	}

	if n := conn.sentCount(); n != 1 {
		t.Fatalf("sent %d replies, want 1", n)
	}

	got := conn.sentAt(0)
	if got.to != "172.31.0.57:68" || !bytes.Equal(replyOption(t, got.b, 53), []byte{dhcpAck}) {
		t.Errorf("replied type % x to %s, want an ACK to 172.31.0.57:68", replyOption(t, got.b, 53), got.to)
	}

	// A LEASE THAT CANNOT BE GRANTED AS IT SAYS IS REFUSED BEFORE A READ, and its socket,
	// handed over open, is closed all the same: it would hold the namespace. Its reads
	// fail, so a missing check fails on the read's error rather than hanging.
	open := &failingConn{fakeConn: fakeConn{closed: make(chan struct{})}}

	bad := aLease()
	bad.Address = netip.MustParseAddr("10.0.0.5")

	if err := ServeDHCP(t.Context(), open, bad, slog.Default()); err == nil ||
		!strings.Contains(err.Error(), "not a gateway") {
		t.Errorf("a lease off its gateway's subnet was served: %v", err)
	}

	if !open.closedAfter {
		t.Error("the socket handed over with a refused lease was left open")
	}
}

// A LEASE IS REFUSED FOR EACH WAY IT COULD NOT BE GRANTED AS IT SAYS.
func TestALeaseThatCannotBeGrantedIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*Lease)
		says   string
	}{
		"a short MAC":           {func(l *Lease) { l.MAC = net.HardwareAddr{2, 0, 0} }, "not an Ethernet address"},
		"an IPv6 address":       {func(l *Lease) { l.Address = netip.MustParseAddr("fd00::57") }, "not an IPv4 address"},
		"the gateway's address": {func(l *Lease) { l.Address = l.Gateway.Addr() }, "not a gateway"},
		"off the subnet":        {func(l *Lease) { l.Address = netip.MustParseAddr("10.0.0.5") }, "not a gateway"},
		"a lease of a minute":   {func(l *Lease) { l.Duration = time.Minute }, "a lease of"},
		"a lease of two days":   {func(l *Lease) { l.Duration = 48 * time.Hour }, "a lease of"},
		"no gateway":            {func(l *Lease) { l.Gateway = netip.Prefix{} }, "not a gateway"},
		"an IPv6 gateway":       {func(l *Lease) { l.Gateway = netip.MustParsePrefix("fd00::1/64") }, "not a gateway"},
	} {
		l := aLease()
		tc.change(&l)

		if err := l.Check(); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Check = %v, want an error saying %q", name, err, tc.says)
		}
	}

	if err := aLease().Check(); err != nil {
		t.Errorf("a grantable lease was refused: %v", err)
	}
}

// A REQUEST THAT IS NOT ETHERNET IS NOT THIS GUEST'S, whatever its hardware address says.
func TestARequestThatIsNotEthernetIsNotAnswered(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func([]byte){
		"another hardware type":  func(b []byte) { b[1] = 6 },
		"another address length": func(b []byte) { b[2] = 8 },
	} {
		raw := request(dhcpRequest, guestMAC, aLease().Address)
		change(raw)

		req, err := parseMessage(raw)
		if err != nil {
			t.Fatal(err)
		}

		if _, _, ok := aLease().reply(req); ok {
			t.Errorf("%s was answered", name)
		}
	}
}

// FuzzParseMessage holds the codec to two properties a broken parser would violate:
// nothing a guest sends makes it panic, and every reply it would send reads back as the
// reply it is.
func FuzzParseMessage(f *testing.F) {
	l := aLease()

	f.Add(request(dhcpRequest, guestMAC, l.Address))
	f.Add(request(dhcpDiscover, guestMAC, netip.Addr{}, option(50, 172, 31, 0, 57), option(54, 172, 31, 0, 1)))
	f.Add(request(dhcpRequest, guestMAC, netip.MustParseAddr("172.31.0.99")))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		req, err := parseMessage(raw)
		if err != nil {
			return
		}

		reply, _, ok := l.reply(req)
		if !ok {
			return
		}

		back, err := parseMessage(reply.encode())
		if err != nil {
			t.Fatalf("a reply does not read back: %v", err)
		}

		if back.op != bootReply || back.xid != req.xid || back.chaddr != req.chaddr ||
			!bytes.Equal(back.options[optType], reply.options[optType]) {
			t.Fatalf("a reply reads back as %+v, want %+v", back, reply)
		}
	})
}
