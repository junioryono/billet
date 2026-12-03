package workspacenet

import (
	"fmt"
	"net/netip"
	"slices"
)

// specialRanges are the IPv4 ranges IANA's special-purpose registry sets aside, which are
// no public destination (https://www.iana.org/assignments/iana-ipv4-special-registry,
// read 2026-12-03): "this network", loopback, IETF protocol assignments, the three
// documentation networks, benchmarking, multicast, and the reserved range with the
// limited broadcast address in it. The internal ranges (internalRanges) are refused
// apart, at every level.
var specialRanges = []string{
	"0.0.0.0/8", "127.0.0.0/8", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
}

// PublicRanges is every public IPv4 destination a workspace whose egress is full may reach
// (#1320): every address but the internal ranges, IANA's special-purpose ranges and onLink,
// the networks of the host's own interfaces, so a LAN the host is on is refused even where
// its addresses are public. As prefixes that cover exactly that and nothing else, none
// overlapping another, so nft's interval set takes them as written.
func PublicRanges(onLink []netip.Prefix) ([]netip.Prefix, error) {
	var excluded []netip.Prefix

	for _, raw := range slices.Concat(internalRanges, specialRanges) {
		excluded = append(excluded, netip.MustParsePrefix(raw))
	}

	for _, p := range onLink {
		if !p.IsValid() || !p.Addr().Is4() {
			return nil, fmt.Errorf("workspacenet: %s is not an IPv4 network", p)
		}

		excluded = append(excluded, p.Masked())
	}

	public := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}

	for _, x := range excluded {
		public = without(public, x)
	}

	slices.SortFunc(public, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })

	return public, nil
}

// without is prefixes with x taken out of them: a prefix x covers is dropped, one that
// covers x is split into halves until x is all that is left out, and one apart from x is
// kept.
func without(prefixes []netip.Prefix, x netip.Prefix) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(prefixes)+x.Bits())

	for _, p := range prefixes {
		switch {
		case !p.Overlaps(x):
			out = append(out, p)
		case p.Bits() >= x.Bits():
			// x covers p: none of it is left.
		default:
			lo, hi := halves(p)
			out = append(out, without([]netip.Prefix{lo, hi}, x)...)
		}
	}

	return out
}

// halves are p's two halves, one bit longer each.
func halves(p netip.Prefix) (netip.Prefix, netip.Prefix) {
	bits := p.Bits() + 1
	lo := netip.PrefixFrom(p.Addr(), bits).Masked()

	b := lo.Addr().As4()
	idx, bit := (bits-1)/8, byte(0x80)>>((bits-1)%8)
	b[idx] |= bit

	return lo, netip.PrefixFrom(netip.AddrFrom4(b), bits)
}
