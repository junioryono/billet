package workspacenet

import (
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// PUBLIC IS EVERY ADDRESS BUT THE INTERNAL, THE SPECIAL-PURPOSE AND THE HOST'S OWN NETWORKS
// (#1320), covered exactly: an address in any of those is in no public prefix, every other
// address is in exactly one, and no two prefixes overlap.
func TestPublicRangesAreEveryAddressButTheExcluded(t *testing.T) {
	t.Parallel()

	onLink := []netip.Prefix{netip.MustParsePrefix("203.0.114.0/23"), netip.MustParsePrefix("45.12.7.130/26")}

	public, err := PublicRanges(onLink)
	if err != nil {
		t.Fatal(err)
	}

	for i, p := range public {
		if !p.Addr().Is4() || p.Masked() != p {
			t.Fatalf("public range %s is not a masked IPv4 prefix", p)
		}

		for _, q := range public[i+1:] {
			if p.Overlaps(q) {
				t.Fatalf("public ranges %s and %s overlap", p, q)
			}
		}
	}

	in := func(a netip.Addr) int {
		n := 0
		for _, p := range public {
			if p.Contains(a) {
				n++
			}
		}

		return n
	}

	excluded := []string{
		"10.1.2.3", "100.64.0.1", "100.127.255.254", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "0.0.0.0", "127.0.0.1", "192.0.0.8", "192.0.2.1", "198.18.0.1", "198.19.255.255",
		"198.51.100.7", "203.0.113.9", "224.0.0.251", "239.255.255.250", "240.0.0.1", "255.255.255.255",
		// THE HOST'S OWN NETWORKS, public addresses or not.
		"203.0.114.1", "203.0.115.254", "45.12.7.129", "45.12.7.191",
		// AND EACH RANGE'S FAR EDGE, so a range narrowed is caught.
		"0.255.255.255", "127.255.255.255", "10.255.255.255", "192.168.255.255", "169.254.255.255",
		"172.31.255.255", "100.127.255.255", "192.0.0.255", "192.0.2.255", "198.51.100.255", "203.0.113.255",
		"198.19.255.255", "239.255.255.255", "255.255.255.255",
	}
	for _, raw := range excluded {
		if n := in(netip.MustParseAddr(raw)); n != 0 {
			t.Errorf("%s is in %d public ranges, want none", raw, n)
		}
	}

	reached := []string{"1.1.1.1", "8.8.8.8", "140.82.112.3", "160.79.104.10", "9.255.255.255", "11.0.0.0",
		"100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.0", "192.167.255.255", "192.169.0.0",
		"203.0.112.255", "203.0.116.0", "45.12.7.127", "45.12.7.192", "223.255.255.255"}
	for _, raw := range reached {
		if n := in(netip.MustParseAddr(raw)); n != 1 {
			t.Errorf("%s is in %d public ranges, want exactly one", raw, n)
		}
	}

	// AND EVERY OTHER ADDRESS, sampled: in a public range exactly when no exclusion holds it.
	var exclusions []netip.Prefix
	for _, raw := range slices.Concat(internalRanges, specialRanges) {
		exclusions = append(exclusions, netip.MustParsePrefix(raw))
	}

	exclusions = append(exclusions, onLink[0].Masked(), onLink[1].Masked())

	r := rand.New(rand.NewPCG(1320, 1230))
	for range 20000 {
		a := netip.AddrFrom4([4]byte{byte(r.UintN(256)), byte(r.UintN(256)), byte(r.UintN(256)), byte(r.UintN(256))})

		want := 1
		if slices.ContainsFunc(exclusions, func(x netip.Prefix) bool { return x.Contains(a) }) {
			want = 0
		}

		if n := in(a); n != want {
			t.Fatalf("%s is in %d public ranges, want %d", a, n, want)
		}
	}

	if _, err := PublicRanges([]netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}); err == nil ||
		!strings.Contains(err.Error(), "is not an IPv4 network") {
		t.Errorf("an IPv6 on-link network answered %v, want refused", err)
	}
}

// WHAT EVERY WORKSPACE IS REFUSED IS THE INTERNAL RANGES, THE HOST'S NETWORKS AND THE DENY LIST
// (#1320), none covering another so an nft set takes them as written: a network inside an
// internal range or another is folded into it, and each is refused exactly.
func TestEveryWorkspaceIsRefusedTheInternalRangesTheHostsNetworksAndTheDenyList(t *testing.T) {
	t.Parallel()

	got, err := RefusedRanges(
		[]netip.Prefix{netip.MustParsePrefix("45.12.7.130/26"), netip.MustParsePrefix("10.9.0.5/24"),
			netip.MustParsePrefix("45.12.7.128/27")},
		[]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32"), netip.MustParsePrefix("192.168.1.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("45.12.7.128/26"),
		netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("203.0.113.7/32"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("the refused ranges are %v, want %v", got, want)
	}

	for i, p := range got {
		for _, q := range got[i+1:] {
			if p.Overlaps(q) {
				t.Errorf("refused ranges %s and %s overlap", p, q)
			}
		}
	}

	if _, err := RefusedRanges(nil, []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}); err == nil ||
		!strings.Contains(err.Error(), "is not an IPv4 network") {
		t.Errorf("an IPv6 deny entry answered %v, want refused", err)
	}
}

// A PUBLIC ADDRESS IS ONE IN A PUBLIC RANGE, and no other (#1437): IsPublic and PublicRanges
// agree on every address, and an IPv6 or IPv4-mapped one is never public.
func TestIsPublicAgreesWithThePublicRanges(t *testing.T) {
	t.Parallel()

	public, err := PublicRanges(nil)
	if err != nil {
		t.Fatal(err)
	}

	inPublic := func(a netip.Addr) bool {
		return slices.ContainsFunc(public, func(p netip.Prefix) bool { return p.Contains(a) })
	}

	r := rand.New(rand.NewPCG(1437, 1437))

	for range 200000 {
		var b [4]byte
		for i := range b {
			b[i] = byte(r.UintN(256))
		}

		a := netip.AddrFrom4(b)
		if IsPublic(a) != inPublic(a) {
			t.Fatalf("IsPublic(%s) = %v, and the public ranges say %v", a, IsPublic(a), inPublic(a))
		}
	}

	for raw, want := range map[string]bool{
		"1.1.1.1": true, "8.8.8.8": true, "203.0.113.7": false, "10.0.0.1": false, "100.64.0.1": false,
		"192.168.1.1": false, "169.254.169.254": false, "127.0.0.1": false, "224.0.0.1": false,
		"255.255.255.255": false, "0.0.0.0": false, "::ffff:1.1.1.1": false, "2606:4700::1111": false,
	} {
		if got := IsPublic(netip.MustParseAddr(raw)); got != want {
			t.Errorf("IsPublic(%s) = %v, want %v", raw, got, want)
		}
	}
}
