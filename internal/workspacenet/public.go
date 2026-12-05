package workspacenet

import (
	"fmt"
	"net/netip"
	"slices"
)

// specialRanges are the IPv4 ranges IANA's special-purpose registry marks not globally
// reachable, which are no public destination
// (https://www.iana.org/assignments/iana-ipv4-special-registry, read 2026-12-03): "this
// network", loopback, IETF protocol assignments, the three documentation networks,
// benchmarking, and the reserved range with the limited broadcast address in it; and
// multicast (224.0.0.0/4), which is no unicast destination. A block the registry marks
// globally reachable (AS112's, AMT's, the deprecated 6to4 relay's) is public. The internal
// ranges (internalRanges) are refused apart, at every level.
var specialRanges = []string{
	"0.0.0.0/8", "127.0.0.0/8", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
}

// IsPublic says whether a is a public IPv4 address: IPv4, not mapped from IPv6, and in
// neither an internal range nor a special-purpose one. A node's own address is one (#1437).
func IsPublic(a netip.Addr) bool {
	if !a.Is4() {
		return false
	}

	for _, raw := range slices.Concat(internalRanges, specialRanges) {
		if netip.MustParsePrefix(raw).Contains(a) {
			return false
		}
	}

	return true
}

// RefusedRanges is what every workspace is refused whatever its level or its list (#1320): the
// internal ranges, the networks the host is on (onLink: its interfaces' and the routes it reaches
// directly, so a LAN the host is on is refused even where its addresses are public), and the
// operator's own deny list (server.workspaces.network.egress.deny); as prefixes none of which
// another covers, so an nft set takes them as written.
func RefusedRanges(onLink, deny []netip.Prefix) ([]netip.Prefix, error) {
	all := make([]netip.Prefix, 0, len(internalRanges)+len(onLink)+len(deny))

	for _, raw := range internalRanges {
		all = append(all, netip.MustParsePrefix(raw))
	}

	for _, p := range slices.Concat(onLink, deny) {
		if !p.IsValid() || !p.Addr().Is4() {
			return nil, fmt.Errorf("workspacenet: %s is not an IPv4 network", p)
		}

		all = append(all, p.Masked())
	}

	// WIDEST FIRST, so a prefix another holds is dropped for it: two prefixes are nested or apart.
	slices.SortFunc(all, func(a, b netip.Prefix) int {
		if a.Bits() != b.Bits() {
			return a.Bits() - b.Bits()
		}

		return a.Addr().Compare(b.Addr())
	})

	var out []netip.Prefix

	for _, p := range all {
		if !slices.ContainsFunc(out, func(k netip.Prefix) bool { return k.Contains(p.Addr()) && k.Bits() <= p.Bits() }) {
			out = append(out, p)
		}
	}

	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })

	return out, nil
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
