package egress

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// routeAttr is one rtnetlink attribute, padded to four bytes.
func routeAttr(kind uint16, value []byte) []byte {
	b := make([]byte, 4, align4(4+len(value)))
	binary.NativeEndian.PutUint16(b[0:2], uint16(4+len(value)))
	binary.NativeEndian.PutUint16(b[2:4], kind)
	b = append(b, value...)

	for len(b)%4 != 0 {
		b = append(b, 0)
	}

	return b
}

// routeMessage is one netlink message of a route dump: its header, an rtmsg and attrs.
func routeMessage(kind uint16, flags uint16, family, dstLen, table, routeType uint8, attrs ...[]byte) []byte {
	body := []byte{family, dstLen, 0, 0, table, 0, 0, routeType, 0, 0, 0, 0}
	for _, a := range attrs {
		body = append(body, a...)
	}

	h := make([]byte, syscall.NLMSG_HDRLEN)
	binary.NativeEndian.PutUint32(h[0:4], uint32(len(h)+len(body)))
	binary.NativeEndian.PutUint16(h[4:6], kind)
	binary.NativeEndian.PutUint16(h[6:8], flags)

	return slices.Concat(h, body)
}

func route(dst string, dstLen uint8, table uint8, attrs ...[]byte) []byte {
	a := netip.MustParseAddr(dst).As4()

	return routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, dstLen, table, syscall.RTN_UNICAST,
		append([][]byte{routeAttr(syscall.RTA_DST, a[:])}, attrs...)...)
}

func done() []byte {
	h := make([]byte, syscall.NLMSG_HDRLEN+4)
	binary.NativeEndian.PutUint32(h[0:4], uint32(len(h)))
	binary.NativeEndian.PutUint16(h[4:6], syscall.NLMSG_DONE)

	return h
}

func gatewayAttr(gw string) []byte {
	a := netip.MustParseAddr(gw).As4()

	return routeAttr(syscall.RTA_GATEWAY, a[:])
}

// hop is one struct rtnexthop with attrs.
func hop(attrs ...[]byte) []byte {
	var body []byte
	for _, a := range attrs {
		body = append(body, a...)
	}

	h := make([]byte, 8)
	binary.NativeEndian.PutUint16(h[0:2], uint16(8+len(body)))

	return slices.Concat(h, body)
}

// THE NETWORKS A HOST REACHES DIRECTLY ARE ITS UNICAST ROUTES WITH NO GATEWAY, IN EVERY TABLE
// (#1320): a link route beside a /32 address is one, so is one in a policy-routing table and a
// multipath route with a hop on a link; a default route is not, with or without a gateway, nor
// one through a gateway or through gateways alone, nor a local or broadcast route, nor an IPv6
// one.
func TestTheHostsLinkRoutesAreItsRoutesWithNoGatewayInEveryTable(t *testing.T) {
	t.Parallel()

	var dump []byte
	for _, m := range [][]byte{
		// THE DEFAULT, through a gateway and with none (a ppp or wg link).
		routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, 0, 254, syscall.RTN_UNICAST, gatewayAttr("192.168.1.254")),
		routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, 0, 254, syscall.RTN_UNICAST),
		// THE MAIN TABLE'S LINK ROUTE, AND A POLICY TABLE'S BESIDE A /32.
		route("192.168.1.0", 24, 254),
		route("45.12.7.128", 26, 100),
		// THROUGH A GATEWAY, and a multipath route through gateways alone.
		route("198.100.0.0", 16, 254, gatewayAttr("1.2.3.4")),
		route("203.0.0.0", 16, 254, routeAttr(syscall.RTA_MULTIPATH,
			append(hop(gatewayAttr("1.2.3.4")), hop(gatewayAttr("1.2.3.5"))...))),
		// A MULTIPATH ROUTE WITH ONE HOP ON A LINK, last and first.
		route("100.200.0.0", 16, 254, routeAttr(syscall.RTA_MULTIPATH,
			append(hop(gatewayAttr("1.2.3.4")), hop()...))),
		route("100.201.0.0", 16, 254, routeAttr(syscall.RTA_MULTIPATH,
			append(hop(), hop(gatewayAttr("1.2.3.4"))...))),
		// LOCAL AND BROADCAST, and an IPv6 route.
		routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, 32, 255, syscall.RTN_LOCAL,
			routeAttr(syscall.RTA_DST, []byte{192, 168, 1, 7})),
		routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, 32, 255, syscall.RTN_BROADCAST,
			routeAttr(syscall.RTA_DST, []byte{192, 168, 1, 255})),
		routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET6, 64, 254, syscall.RTN_UNICAST),
		done(),
	} {
		dump = append(dump, m...)
	}

	got, err := parseRouteDump(dump)
	if err != nil {
		t.Fatal(err)
	}

	want := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("45.12.7.128/26"),
		netip.MustParsePrefix("100.200.0.0/16"), netip.MustParsePrefix("100.201.0.0/16"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("the link routes read as %v, want %v", got, want)
	}
}

// A ROUTE DUMP THAT CANNOT BE READ WHOLE IS COULD-NOT-TELL, never a table with a route left out.
func TestARouteDumpThatCannotBeReadWholeIsCouldNotTell(t *testing.T) {
	t.Parallel()

	link := route("192.168.1.0", 24, 254)

	for name, c := range map[string]struct {
		dump []byte
		want string
	}{
		"no end": {link, "not read to their end"},
		"changed under it": {append(routeMessage(syscall.RTM_NEWROUTE, nlmFDumpIntr, syscall.AF_INET, 24, 254,
			syscall.RTN_UNICAST, routeAttr(syscall.RTA_DST, []byte{192, 168, 1, 0})), done()...), "changed while"},
		"a nexthop object": {append(route("10.9.0.0", 16, 254, routeAttr(rtaNHID, []byte{1, 0, 0, 0})), done()...),
			"nexthop object"},
		"no destination": {append(routeMessage(syscall.RTM_NEWROUTE, 0, syscall.AF_INET, 24, 254,
			syscall.RTN_UNICAST), done()...), "names no destination"},
		"a truncated hop": {append(route("10.9.0.0", 16, 254, routeAttr(syscall.RTA_MULTIPATH, []byte{1, 2, 3})),
			done()...), "shorter than its header"},
		"an error": {func() []byte {
			m := routeMessage(syscall.NLMSG_ERROR, 0, 0, 0, 0, 0)

			return m
		}(), "refused"},
		"an end with an error": {append(slices.Clone(link), doneWith(-4)...), "ended its list"},
		"an overrun":           {append(slices.Clone(link), routeMessage(syscall.NLMSG_OVERRUN, 0, 0, 0, 0, 0)...), "overran"},
		"past its end":         {slices.Concat(link, done(), route("10.9.0.0", 16, 254)), "past its end"},
		"a gateway of no width": {append(route("10.9.0.0", 16, 254, routeAttr(syscall.RTA_GATEWAY, nil)), done()...),
			"gateway is not an IPv4 address"},
		"a via that does not read": {append(route("10.9.0.0", 16, 254, routeAttr(rtaVia, []byte{2, 0, 1})), done()...),
			"via does not read"},
		"a bad hop after a direct one": {append(route("10.9.0.0", 16, 254, routeAttr(syscall.RTA_MULTIPATH,
			append(hop(), hop(routeAttr(syscall.RTA_GATEWAY, []byte{1, 2}))...))), done()...),
			"gateway is not an IPv4 address"},
	} {
		if got, err := parseRouteDump(c.dump); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: read as %v (%v), want refused saying %q", name, got, err, c.want)
		}
	}
}

// doneWith is a dump's end carrying status.
func doneWith(status int32) []byte {
	h := done()
	binary.NativeEndian.PutUint32(h[syscall.NLMSG_HDRLEN:], uint32(status))

	return h
}
