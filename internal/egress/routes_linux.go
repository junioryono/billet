package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// linkRoutes is every IPv4 network this host reaches directly by a route of its own (#1320), in
// every routing table, read from the kernel over rtnetlink: an address given as a /32 with a link
// route beside it, a point-to-point peer, or a network a policy-routing table reaches on a link,
// is on the host's network though no interface's mask says so.
func linkRoutes() ([]netip.Prefix, error) {
	dump, err := syscall.NetlinkRIB(syscall.RTM_GETROUTE, syscall.AF_INET)
	if err != nil {
		return nil, fmt.Errorf("egress: dump this host's routes: %w", err)
	}

	return parseRouteDump(dump)
}

const (
	// nlmFDumpIntr marks a message of a dump the kernel's tables changed under (NLM_F_DUMP_INTR).
	nlmFDumpIntr = 0x10
	// rtaVia is a gateway of another family (RTA_VIA), and rtaNHID a route through a nexthop
	// object, whose gateway is in the object, not the route (RTA_NH_ID).
	rtaVia  = 18
	rtaNHID = 30
)

// parseRouteDump reads an RTM_GETROUTE dump: every unicast IPv4 route with a destination and no
// gateway, in any table, as the network it reaches. A default route is none of the host's
// networks, through a gateway or a tunnel's link alike. A dump that does not end, ends with an
// error, overran, has anything after its end, the kernel says changed under it, or holds a
// message that does not read is could-not-tell, never a route left out; so is a route through a
// nexthop object, whose gateway this does not read.
func parseRouteDump(dump []byte) ([]netip.Prefix, error) {
	msgs, err := syscall.ParseNetlinkMessage(dump)
	if err != nil {
		return nil, fmt.Errorf("egress: read this host's routes: %w", err)
	}

	var out []netip.Prefix

	for i, m := range msgs {
		if m.Header.Flags&nlmFDumpIntr != 0 {
			return nil, errors.New("egress: this host's routes changed while they were read")
		}

		switch m.Header.Type {
		case syscall.NLMSG_DONE:
			// ITS STATUS IS THE DUMP'S: the kernel ends a failed dump with a negative errno here.
			if len(m.Data) < 4 || int32(binary.NativeEndian.Uint32(m.Data[:4])) != 0 {
				return nil, errors.New("egress: the kernel ended its list of this host's routes with an error")
			}

			if i != len(msgs)-1 {
				return nil, errors.New("egress: the list of this host's routes goes on past its end")
			}

			return out, nil
		case syscall.NLMSG_ERROR:
			return nil, errors.New("egress: the kernel refused to list this host's routes")
		case syscall.NLMSG_OVERRUN:
			return nil, errors.New("egress: the list of this host's routes overran")
		case syscall.RTM_NEWROUTE:
		default:
			continue
		}

		p, ok, err := linkRoute(&m)
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, p)
		}
	}

	return nil, errors.New("egress: this host's routes were not read to their end")
}

// linkRoute is the network m reaches directly, when it is a unicast IPv4 route with a
// destination and no gateway.
func linkRoute(m *syscall.NetlinkMessage) (netip.Prefix, bool, error) {
	if len(m.Data) < syscall.SizeofRtMsg {
		return netip.Prefix{}, false, errors.New("egress: a route that is shorter than its header")
	}

	family, dstLen, kind := m.Data[0], int(m.Data[1]), m.Data[7]
	if family != syscall.AF_INET || kind != syscall.RTN_UNICAST || dstLen == 0 {
		return netip.Prefix{}, false, nil
	}

	if dstLen > 32 {
		return netip.Prefix{}, false, fmt.Errorf("egress: an IPv4 route of /%d", dstLen)
	}

	attrs, err := syscall.ParseNetlinkRouteAttr(m)
	if err != nil {
		return netip.Prefix{}, false, fmt.Errorf("egress: read a route's attributes: %w", err)
	}

	var (
		dst      netip.Addr
		gateway  bool
		onLinkNH bool
	)

	for _, a := range attrs {
		switch a.Attr.Type {
		case syscall.RTA_DST:
			addr, ok := netip.AddrFromSlice(a.Value)
			if !ok || !addr.Is4() {
				return netip.Prefix{}, false, errors.New("egress: a route's destination is not an IPv4 address")
			}

			dst = addr
		case syscall.RTA_GATEWAY:
			if len(a.Value) != 4 {
				return netip.Prefix{}, false, errors.New("egress: a route's gateway is not an IPv4 address")
			}

			gateway = true
		case rtaVia:
			if !validVia(a.Value) {
				return netip.Prefix{}, false, errors.New("egress: a route's via does not read")
			}

			gateway = true
		case syscall.RTA_MULTIPATH:
			direct, err := anyHopDirect(a.Value)
			if err != nil {
				return netip.Prefix{}, false, err
			}

			if direct {
				onLinkNH = true
			} else {
				gateway = true
			}
		case rtaNHID:
			return netip.Prefix{}, false, errors.New("egress: a route goes through a nexthop object, whose gateway " +
				"this node does not read, so which networks this host reaches directly is not known")
		}
	}

	if !dst.IsValid() {
		return netip.Prefix{}, false, errors.New("egress: a route names no destination")
	}

	if gateway && !onLinkNH {
		return netip.Prefix{}, false, nil
	}

	return netip.PrefixFrom(dst, dstLen).Masked(), true, nil
}

// anyHopDirect answers whether any next hop of an RTA_MULTIPATH value has no gateway, so that the
// route reaches its network directly through it. Every hop and every attribute is read to its
// end before it answers: one that does not read is could-not-tell, wherever it is.
func anyHopDirect(b []byte) (bool, error) {
	const hopHeader = 8 // struct rtnexthop: length, flags, hops, ifindex.

	if len(b) == 0 {
		return false, errors.New("egress: a multipath route names no next hop")
	}

	direct := false

	for len(b) > 0 {
		if len(b) < hopHeader {
			return false, errors.New("egress: a multipath route's next hop is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		if n < hopHeader || n > len(b) {
			return false, errors.New("egress: a multipath route's next hop does not fit its route")
		}

		hasGateway, err := hopHasGateway(b[hopHeader:n])
		if err != nil {
			return false, err
		}

		direct = direct || !hasGateway

		b = b[min(align4(n), len(b)):]
	}

	return direct, nil
}

// hopHasGateway reads one next hop's attributes, every one, for a gateway: an IPv4 address, or a
// via naming a family and an address of its width.
func hopHasGateway(b []byte) (bool, error) {
	gateway := false

	for len(b) > 0 {
		if len(b) < syscall.SizeofRtAttr {
			return false, errors.New("egress: a next hop's attribute is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		kind := binary.NativeEndian.Uint16(b[2:4])

		if n < syscall.SizeofRtAttr || n > len(b) {
			return false, errors.New("egress: a next hop's attribute does not fit it")
		}

		value := b[syscall.SizeofRtAttr:n]

		switch kind {
		case syscall.RTA_GATEWAY:
			if len(value) != 4 {
				return false, errors.New("egress: a next hop's gateway is not an IPv4 address")
			}

			gateway = true
		case rtaVia:
			if !validVia(value) {
				return false, errors.New("egress: a next hop's via does not read")
			}

			gateway = true
		}

		b = b[min(align4(n), len(b)):]
	}

	return gateway, nil
}

// validVia reads an RTA_VIA value: a family and an address of that family's width.
func validVia(v []byte) bool {
	if len(v) < 2 {
		return false
	}

	switch binary.NativeEndian.Uint16(v[0:2]) {
	case syscall.AF_INET:
		return len(v) == 2+4
	case syscall.AF_INET6:
		return len(v) == 2+16
	default:
		return false
	}
}

func align4(n int) int { return (n + 3) &^ 3 }
