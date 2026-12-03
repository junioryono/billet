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
// gateway, in any table, as the network it reaches. A dump that does not end, that the kernel
// says changed under it, or that holds a message that does not read is could-not-tell, never a
// route left out; so is a route through a nexthop object, whose gateway this does not read.
func parseRouteDump(dump []byte) ([]netip.Prefix, error) {
	msgs, err := syscall.ParseNetlinkMessage(dump)
	if err != nil {
		return nil, fmt.Errorf("egress: read this host's routes: %w", err)
	}

	var out []netip.Prefix

	for _, m := range msgs {
		if m.Header.Flags&nlmFDumpIntr != 0 {
			return nil, errors.New("egress: this host's routes changed while they were read")
		}

		switch m.Header.Type {
		case syscall.NLMSG_DONE:
			return out, nil
		case syscall.NLMSG_ERROR:
			return nil, errors.New("egress: the kernel refused to list this host's routes")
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
		case syscall.RTA_GATEWAY, rtaVia:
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
// route reaches its network directly through it.
func anyHopDirect(b []byte) (bool, error) {
	const hopHeader = 8 // struct rtnexthop: length, flags, hops, ifindex.

	if len(b) == 0 {
		return false, errors.New("egress: a multipath route names no next hop")
	}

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

		if !hasGateway {
			return true, nil
		}

		b = b[min(align4(n), len(b)):]
	}

	return false, nil
}

// hopHasGateway reads one next hop's attributes for a gateway.
func hopHasGateway(b []byte) (bool, error) {
	for len(b) > 0 {
		if len(b) < syscall.SizeofRtAttr {
			return false, errors.New("egress: a next hop's attribute is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		kind := binary.NativeEndian.Uint16(b[2:4])

		if n < syscall.SizeofRtAttr || n > len(b) {
			return false, errors.New("egress: a next hop's attribute does not fit it")
		}

		if kind == syscall.RTA_GATEWAY || kind == rtaVia {
			return true, nil
		}

		b = b[min(align4(n), len(b)):]
	}

	return false, nil
}

func align4(n int) int { return (n + 3) &^ 3 }
