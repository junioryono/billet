//go:build linux

package egress

import (
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// A PUBLIC WORKSPACE, IN THE KERNEL (#1320): it reaches an arbitrary public host it named no
// list for, and is refused an internal range, the metadata address, a special-purpose range,
// a neighbour on the host's own network though that network is public, the host itself, a public
// address the operator's deny list names, an outside resolver and IPv6; and its rules are the
// reason, put back after a flush and after
// the node's process is replaced.
//
// The host's uplink network here, 192.0.3.0/24, is public and on-link, which is what the host's
// LAN is under a full workspace's definition of public; 192.0.3.2 is a neighbour on it.
func TestRealEgressGivesAPublicWorkspaceEveryPublicDestination(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	// THE UPSTREAM OFF THE GATEWAY, so only the node's resolver answers there, which the control
	// before the rules proves.
	n := newRealNetworkWith(t, Routed, false)

	upstream := netip.MustParseAddrPort("127.0.0.1:5353")
	n.upstream.serveOn(t, upstream)

	public := netip.MustParseAddr("1.1.1.1")
	internal := netip.MustParseAddr("10.200.0.1")
	metadata := netip.MustParseAddr("169.254.169.254")
	neighbour := netip.MustParseAddr("192.0.3.2")
	denied := netip.MustParseAddr("1.0.0.1")

	// BEYOND THE HOST, routed to as the internet is; the neighbour is on the uplink already.
	for _, a := range []netip.Addr{public, internal, metadata, denied} {
		sh(t, "ip", "-n", n.netNS, "addr", "add", a.String()+"/32", "dev", "lo")
		takeAway("ip", "route", "del", a.String()+"/32")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.3.2")
	}

	inNamespace(t, n.netNS, func() {
		for _, a := range []netip.Addr{public, internal, metadata, neighbour, denied} {
			n.listen(a, 443)
		}
	})

	// THE CONTROLS: every one of them answers before there are rules, or a refusal below could
	// be nothing to do with them.
	for _, a := range []netip.Addr{public, internal, metadata, neighbour, denied, realHardcode} {
		n.mustConnect(a, 443)
	}

	n.mustConnect(realOutside, 53)

	if rcode, err := n.resolve("udp4", n.gateway, "control.test."); err == nil {
		t.Fatalf("control: something answered on the gateway before there was a resolver: %v", rcode)
	}

	// A FEW TRIES, as the list's test takes them: neighbour discovery on fresh links can lose the
	// first.
	var sixErr error

	for range 4 {
		if sixErr = n.connect6(); sixErr == nil {
			break
		}
	}

	if sixErr != nil {
		t.Fatalf("control: an IPv6 connect: %v", sixErr)
	}

	dir := t.TempDir()
	h := realHost(t, dir)
	a := realAttachment(n, Routed)
	a.Upstream = upstream

	p, err := Public().WithDeny([]netip.Prefix{netip.PrefixFrom(denied, 32)})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, p); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	refusesWhatItMust := func(when string) {
		t.Helper()

		// NO NAME AND NO LIST: an address nothing answered is reached.
		n.mustConnect(public, 443)

		for _, addr := range []netip.Addr{internal, metadata, neighbour, denied, realHardcode} {
			n.mustBeRefused(addr, 443)
		}

		n.mustBeRefused(n.other, guestCachePort)
		n.mustBeRefused(realOutside, 53)

		if err := n.connect6(); err == nil {
			t.Fatalf("%s: an IPv6 connect succeeded", when)
		}
	}

	refusesWhatItMust("attached")

	// EVERY NAME IS ANSWERED, through the node's resolver alone.
	n.mustResolve("udp4", "anything.test.", dnsmessage.RCodeSuccess)

	// A FLUSH: put back at the next sweep.
	sh(t, "nft", "flush", "table", "inet", "billet_egress_routed")
	h.verify(t.Context())
	refusesWhatItMust("after a flush")

	// THE NODE'S PROCESS REPLACED: the next one puts back what the file says.
	h.HandOver(t.Context())
	h.Close()

	next := realHost(t, dir)
	next.Reconcile(t.Context(), map[string]bool{a.Key: true})

	if g := next.live[a.Key]; g == nil || !g.policy.IsPublic() ||
		!slices.Equal(g.policy.Deny(), []netip.Prefix{netip.PrefixFrom(denied, 32)}) {
		t.Fatal("the next process did not take the public workspace back as public with its deny list")
	}

	refusesWhatItMust("after the process was replaced")
	n.mustResolve("udp4", "another.test.", dnsmessage.RCodeSuccess)

	next.Detach(t.Context(), a.Key)

	// AND THE RULES WERE THE REASON: gone, every one of them answers again.
	for _, addr := range []netip.Addr{internal, metadata, neighbour, denied, realHardcode} {
		n.mustConnect(addr, 443)
	}

	n.mustConnect(realOutside, 53)

	if err := n.connect6(); err != nil {
		t.Fatalf("after the rules: an IPv6 connect: %v", err)
	}
}
