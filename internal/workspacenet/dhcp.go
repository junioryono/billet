package workspacenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"
)

// Lease is the one address a workspace's namespace hands its guest: the golden's, which
// the guest resumes holding, with the golden's gateway.
//
// THE NAMESPACE ANSWERS ITS GUEST'S DHCP because nothing else there can. A fork resumes
// with the golden's lease and its timers, granted by the bridge's dnsmasq for an hour,
// and inside its own namespace that server is unreachable: without an answer its client
// drops the address when the lease runs out and the workspace loses its network.
type Lease struct {
	// MAC is the guest's hardware address, the golden's. A request from any other is
	// not this guest's and is not answered.
	MAC net.HardwareAddr
	// Address is the guest's address, the golden's.
	Address netip.Addr
	// Gateway is the guest's gateway and subnet, the golden's: the router and the
	// server identifier, which is where the guest sends a renewal.
	Gateway netip.Prefix
	// Duration is how long each grant lasts.
	Duration time.Duration
}

// DefaultLeaseTime is each grant's length: the host role's dnsmasq grants an hour, so a
// fork renews on the schedule its golden's lease set.
const DefaultLeaseTime = time.Hour

// Check refuses a lease that could not be granted as it says.
func (l Lease) Check() error {
	switch {
	case len(l.MAC) != 6:
		return fmt.Errorf("workspacenet: %s is not an Ethernet address", l.MAC)
	case !l.Address.IsValid() || !l.Address.Is4():
		return fmt.Errorf("workspacenet: %s is not an IPv4 address", l.Address)
	case !l.Gateway.IsValid() || !l.Gateway.Addr().Is4() || !l.Gateway.Contains(l.Address) ||
		l.Gateway.Addr() == l.Address:
		return fmt.Errorf("workspacenet: %s is not a gateway on %s's subnet", l.Gateway, l.Address)
	case l.Duration < 2*time.Minute || l.Duration > 24*time.Hour:
		return fmt.Errorf("workspacenet: a lease of %s", l.Duration)
	}

	return nil
}

// The DHCP message types this answers, and the ones it sends (RFC 2132 9.6).
const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6
)

// The options this reads and writes (RFC 2132).
const (
	optPad        = 0
	optSubnetMask = 1
	optRouter     = 3
	optDNS        = 6
	optRequested  = 50
	optLeaseTime  = 51
	optType       = 53
	optServerID   = 54
	optRenewal    = 58
	optRebinding  = 59
	optClientID   = 61
	optEnd        = 255
)

// The fixed part of a BOOTP message and the cookie that follows it (RFC 2131 2).
const (
	bootRequest = 1
	bootReply   = 2
	htypeEther  = 1
	headerLen   = 236
	// maxMessage bounds what is read: a guest writes it, and nothing it may send is
	// longer than an Ethernet frame.
	maxMessage = 1500
)

var magicCookie = []byte{99, 130, 83, 99}

// The ports DHCP runs on.
const (
	serverPort = 67
	clientPort = 68
)

// message is the part of a DHCP message this reads or writes.
type message struct {
	op      byte
	htype   byte
	hlen    byte
	xid     uint32
	flags   uint16
	ciaddr  netip.Addr
	yiaddr  netip.Addr
	chaddr  [16]byte
	options map[byte][]byte
}

// errNotDHCP says a datagram is not a DHCP message this reads. It is never quoted:
// a guest wrote it.
var errNotDHCP = errors.New("workspacenet: not a DHCP message")

// parseMessage reads a DHCP message, bounded, refusing anything malformed rather than
// reading part of it.
func parseMessage(b []byte) (message, error) {
	if len(b) < headerLen+len(magicCookie) || len(b) > maxMessage {
		return message{}, errNotDHCP
	}

	if !bytes.Equal(b[headerLen:headerLen+len(magicCookie)], magicCookie) {
		return message{}, errNotDHCP
	}

	m := message{
		op: b[0], htype: b[1], hlen: b[2],
		xid:     binary.BigEndian.Uint32(b[4:8]),
		flags:   binary.BigEndian.Uint16(b[10:12]),
		ciaddr:  netip.AddrFrom4([4]byte(b[12:16])),
		yiaddr:  netip.AddrFrom4([4]byte(b[16:20])),
		options: map[byte][]byte{},
	}
	copy(m.chaddr[:], b[28:44])

	for opts := b[headerLen+len(magicCookie):]; len(opts) > 0; {
		code := opts[0]

		switch code {
		case optPad:
			opts = opts[1:]

			continue
		case optEnd:
			return m, nil
		}

		if len(opts) < 2 || len(opts) < 2+int(opts[1]) {
			return message{}, errNotDHCP
		}

		// THE FIRST OF A REPEATED OPTION, which is all this answers by: a concatenation
		// (RFC 3396) is for long values, and nothing this reads is one.
		if _, seen := m.options[code]; !seen {
			m.options[code] = opts[2 : 2+int(opts[1])]
		}

		opts = opts[2+int(opts[1]):]
	}

	// NO END OPTION is a message cut short, not one this can answer.
	return message{}, errNotDHCP
}

// encode writes a reply.
func (m message) encode() []byte {
	b := make([]byte, headerLen, headerLen+len(magicCookie)+64)
	b[0], b[1], b[2] = m.op, m.htype, m.hlen
	binary.BigEndian.PutUint32(b[4:8], m.xid)
	binary.BigEndian.PutUint16(b[10:12], m.flags)

	if m.ciaddr.Is4() {
		a := m.ciaddr.As4()
		copy(b[12:16], a[:])
	}

	if m.yiaddr.Is4() {
		a := m.yiaddr.As4()
		copy(b[16:20], a[:])
	}

	copy(b[28:44], m.chaddr[:])
	b = append(b, magicCookie...)

	// IN A FIXED ORDER, the message type first as RFC 2131 4.1 asks, so a reply's bytes
	// are a function of the request and the lease.
	for _, code := range []byte{optType, optServerID, optLeaseTime, optRenewal, optRebinding, optSubnetMask,
		optRouter, optDNS, optClientID} {
		if v, ok := m.options[code]; ok {
			b = append(b, code, byte(len(v)))
			b = append(b, v...)
		}
	}

	return append(b, optEnd)
}

// reply is what the lease answers req with, and where to send it; ok is false for a
// request this does not answer.
//
// ONE GUEST, ONE ADDRESS. A request from another hardware address is not this guest's;
// a request naming another server is for that server; a request for any address but
// the lease's is refused, so the guest falls back to discovering, and is offered the
// lease's again. Declines, releases and informs change nothing about the one address
// there is, and are not answered.
func (l Lease) reply(req message) (message, netip.AddrPort, bool) {
	if req.op != bootRequest || req.htype != htypeEther || req.hlen != 6 || !bytes.Equal(req.chaddr[:6], l.MAC) {
		return message{}, netip.AddrPort{}, false
	}

	kind := req.options[optType]
	if len(kind) != 1 {
		return message{}, netip.AddrPort{}, false
	}

	server := l.Gateway.Addr()

	if id, ok := req.options[optServerID]; ok && (len(id) != 4 || netip.AddrFrom4([4]byte(id)) != server) {
		return message{}, netip.AddrPort{}, false
	}

	var answer byte

	switch kind[0] {
	case dhcpDiscover:
		answer = dhcpOffer
	case dhcpRequest:
		// THE ADDRESS ASKED FOR: the requested-address option while selecting or after a
		// reboot, the client's own while renewing or rebinding (RFC 2131 4.3.2).
		asked := req.ciaddr
		if v, ok := req.options[optRequested]; ok && len(v) == 4 {
			asked = netip.AddrFrom4([4]byte(v))
		}

		answer = dhcpAck
		if asked != l.Address || !ciaddrIs(req, l.Address) {
			answer = dhcpNak
		}
	default:
		return message{}, netip.AddrPort{}, false
	}

	out := message{
		op: bootReply, htype: req.htype, hlen: req.hlen, xid: req.xid, flags: req.flags, chaddr: req.chaddr,
		options: map[byte][]byte{optType: {answer}, optServerID: addr4(server)},
	}

	// THE CLIENT'S IDENTIFIER, ECHOED, as RFC 6842 asks of a server, NAK included: the
	// guest's networkd sends one (ClientIdentifier=mac in the image), and a client may
	// match a reply by it. Bounded by the option's own length byte.
	if id, ok := req.options[optClientID]; ok && len(id) > 0 {
		out.options[optClientID] = bytes.Clone(id)
	}

	// A NAK IS BROADCAST, and holds nothing but its type and the server's (RFC 2131 4.3.2):
	// the client it refuses may not hold the address a unicast would be sent to.
	if answer == dhcpNak {
		return out, netip.AddrPortFrom(netip.AddrFrom4([4]byte{255, 255, 255, 255}), clientPort), true
	}

	seconds := uint32(l.Duration / time.Second)
	mask := net.CIDRMask(l.Gateway.Bits(), 32)

	// THE ADDRESSES ARE THE LEASE'S, NEVER THE REQUEST'S: a request names whatever it
	// likes in ciaddr, and a reply sent there would be a datagram the guest aimed.
	if req.ciaddr == l.Address {
		out.ciaddr = l.Address
	}

	out.yiaddr = l.Address
	out.options[optLeaseTime] = binary.BigEndian.AppendUint32(nil, seconds)
	out.options[optRenewal] = binary.BigEndian.AppendUint32(nil, seconds/2)
	out.options[optRebinding] = binary.BigEndian.AppendUint32(nil, seconds/8*7)
	out.options[optSubnetMask] = []byte(mask)
	out.options[optRouter] = addr4(server)
	// THE GATEWAY IS THE RESOLVER: the namespace sends DNS to it on to the host's.
	out.options[optDNS] = addr4(server)

	// TO THE LEASE'S ADDRESS WHEN THE CLIENT SAYS IT HOLDS IT, renewing or rebinding;
	// otherwise broadcast, since a client discovering holds no address to be sent to.
	if out.ciaddr.IsValid() {
		return out, netip.AddrPortFrom(l.Address, clientPort), true
	}

	return out, netip.AddrPortFrom(netip.AddrFrom4([4]byte{255, 255, 255, 255}), clientPort), true
}

// ciaddrIs reports whether a request's client address is unset or is addr: the only two
// a client of this lease can truthfully hold.
func ciaddrIs(req message, addr netip.Addr) bool {
	return req.ciaddr.IsUnspecified() || req.ciaddr == addr
}

func addr4(a netip.Addr) []byte {
	v := a.As4()

	return v[:]
}

// ServeDHCP answers the guest's DHCP on conn, a socket on the namespace's server port,
// until ctx ends or conn fails. What the guest sends that this does not answer is
// dropped without a word: a log line per malformed datagram is a log a guest writes.
func ServeDHCP(ctx context.Context, conn net.PacketConn, lease Lease, log *slog.Logger) error {
	// THE SOCKET IS CLOSED ON EVERY WAY OUT, a refused lease's and a failed read's
	// included: it is in the namespace, and an open one would keep the namespace alive
	// past its workspace.
	defer func() { _ = conn.Close() }()

	if err := lease.Check(); err != nil {
		return err
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	buf := make([]byte, maxMessage+1)
	warned := false

	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			// THE END OF ctx IS THE ORDINARY END OF SERVING, not a failure to read.
			if ctx.Err() != nil {
				return nil
			}

			return fmt.Errorf("workspacenet: read the guest's DHCP: %w", err)
		}

		req, err := parseMessage(buf[:n])
		if err != nil {
			continue
		}

		reply, to, ok := lease.reply(req)
		if !ok {
			continue
		}

		if _, err := conn.WriteTo(reply.encode(), net.UDPAddrFromAddrPort(to)); err != nil && !warned {
			// A REPLY THAT COULD NOT BE SENT is the guest's retry's to answer: it sends
			// again, and nothing here would do better by stopping. SAID ONCE, since the
			// guest sends as often as it likes.
			warned = true

			log.Warn("could not answer a workspace guest's DHCP", "to", to, "error", err)
		}
	}
}
