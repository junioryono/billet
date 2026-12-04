package workspacenet

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func aBinding() Binding {
	return Binding{
		Guest: "bt-7", Gateway: netip.MustParsePrefix("172.31.0.1/24"),
		Resolver: netip.MustParseAddr("10.77.0.29"), PreviewPorts: []uint16{8080, 3000},
	}
}

// THE NAMESPACE'S RULES ARE THE POLICY, in the order it needs: the guest's DNS to its
// gateway goes to the host's resolver, nothing new reaches the guest from the veth, the
// namespace answers DHCP and nothing else the guest sends it, and the only new
// connection toward the guest is one made in the namespace to a preview port.
func TestTheNamespaceRulesAdmitOnlyWhatAWorkspaceNeeds(t *testing.T) {
	t.Parallel()

	s, err := NamespaceScript(aBinding())
	if err != nil {
		t.Fatal(err)
	}

	at := -1

	for _, want := range []string{
		"add table inet billet_ws",
		"flush table inet billet_ws",
		"add element inet billet_ws previews { 8080, 3000 }",
		`prerouting iifname "bt-7" ip daddr 172.31.0.1 meta l4proto { tcp, udp } th dport 53 dnat ip to 10.77.0.29:53`,
		`postrouting oifname "veth0" masquerade`,
		"forward { type filter hook forward priority filter; policy drop; }",
		"forward ct state established,related accept",
		`forward iifname "bt-7" oifname "veth0" accept`,
		"input { type filter hook input priority filter; policy drop; }",
		`input iifname "lo" accept`,
		"input ct state established,related accept",
		`input iifname "bt-7" udp sport 68 udp dport 67 accept`,
		// THE DHCP REPLY FIRST, so the reply to a renewal, an established connection's, is
		// counted rather than taken by the rule after it.
		`output oifname "bt-7" udp sport 67 udp dport 68 counter accept`,
		`output oifname "bt-7" ct state established,related accept`,
		`output oifname "bt-7" tcp dport @previews ct state new accept`,
		`output oifname "bt-7" drop`,
	} {
		i := strings.Index(s, want)
		if i <= at {
			t.Fatalf("%q is missing or out of order:\n%s", want, s)
		}

		at = i
	}

	// EVERY CHAIN HOLDS WHAT THE POLICY NEEDS AND NOTHING ELSE, counted by hand, so a rule
	// added or lost in rendering is seen here and not only on a real kernel.
	want := RuleCounts{
		"inet billet_ws prerouting": 1, "inet billet_ws postrouting": 1, "inet billet_ws forward": 2,
		"inet billet_ws input": 3, "inet billet_ws output": 4,
	}

	if got := ScriptRules(s); len(got) != len(want) {
		t.Errorf("the namespace's rules fill chains %v, want %v", got, want)
	} else {
		for chain, n := range want {
			if got[chain] != n {
				t.Errorf("chain %s holds %d rules, want %d", chain, got[chain], n)
			}
		}
	}

	// NOTHING FROM THE VETH TOWARD THE GUEST BUT A REPLY: no forward rule names the veth
	// as where a packet came from.
	if strings.Contains(s, `iifname "veth0"`) {
		t.Errorf("the namespace admits something from the veth by name:\n%s", s)
	}

	// NO PORT, NO ELEMENT, AND THE SET STILL THERE FOR THE RULE THAT NAMES IT.
	b := aBinding()
	b.PreviewPorts = nil

	if s, err := NamespaceScript(b); err != nil || strings.Contains(s, "add element") ||
		!strings.Contains(s, "add set inet billet_ws previews") {
		t.Errorf("a workspace with no preview ports renders %v:\n%s", err, s)
	}
}

// A BINDING THAT WOULD NOT RENDER AS IT SAYS IS REFUSED, never rendered.
func TestABindingThatCannotRenderIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*Binding){
		"a device name that is an option": func(b *Binding) { b.Guest = "-bt" },
		"a device name with a quote":      func(b *Binding) { b.Guest = `bt"7` },
		"no gateway":                      func(b *Binding) { b.Gateway = netip.Prefix{} },
		"an IPv6 gateway":                 func(b *Binding) { b.Gateway = netip.MustParsePrefix("fd00::1/64") },
		"a gateway with no room":          func(b *Binding) { b.Gateway = netip.MustParsePrefix("172.31.0.1/31") },
		"no resolver":                     func(b *Binding) { b.Resolver = netip.Addr{} },
		"preview port zero":               func(b *Binding) { b.PreviewPorts = []uint16{0} },
	} {
		b := aBinding()
		change(&b)

		if s, err := NamespaceScript(b); err == nil {
			t.Errorf("%s: rendered\n%s", name, s)
		}
	}
}

// testStorageMark is the egress package's StorageMark, which this package may not import.
const testStorageMark = 0xb1e80000

// testGuestNets are a node's bridges' subnets, given unmasked as an address is.
var testGuestNets = []netip.Prefix{netip.MustParsePrefix("172.31.0.1/24"), netip.MustParsePrefix("172.30.0.1/24")}

// testHostRules are a node's host rules.
func testHostRules(pool netip.Prefix) HostRules {
	return HostRules{Pool: pool, StorageMark: testStorageMark, GuestNets: testGuestNets}
}

// THE HOST REFUSES EVERY NEW CONNECTION TOWARD A WORKSPACE, from anywhere, lets one reach
// the host only through its resolver and its storage network's daemons by their mark,
// and masquerades the range on its way out. Each base chain is flushed before its rules
// go back, or a second run would double them.
func TestTheHostRulesKeepEveryWorkspaceToItself(t *testing.T) {
	t.Parallel()

	s, err := HostScript(testHostRules(netip.MustParsePrefix("10.77.0.0/18")))
	if err != nil {
		t.Fatal(err)
	}

	at := -1

	for _, want := range []string{
		`forward iifname "bw-*" oifname "bw-*" counter drop`,
		`forward oifname "bw-*" ct state new counter drop`,
		// NO GUEST NETWORK, THE STORAGE MARK'S INCLUDED: the range and the bridges, masked.
		`forward iifname "bw-*" ip daddr { 10.77.0.0/18, 172.31.0.0/24, 172.30.0.0/24 } counter drop`,
		// THE GUARD'S REFUSAL OF A BRIDGE GUEST'S INTERNAL RANGES, made for a workspace.
		// BUT ITS STORAGE NETWORK, by the mark its own chain set (#513).
		`forward iifname "bw-*" meta mark != 0xb1e80000 ip daddr { 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, ` +
			`172.16.0.0/12, 192.168.0.0/16 } counter drop`,
		`input iifname "bw-*" ct status dnat ct original proto-dst 53 accept`,
		`input iifname "bw-*" meta mark 0xb1e80000 ip daddr != { 10.77.0.0/18, 172.31.0.0/24, 172.30.0.0/24 } accept`,
		`input iifname "bw-*" counter drop`,
		`output oifname "bw-*" ct state new counter drop`,
		`postrouting ip saddr 10.77.0.0/18 oifname != "bw-*" masquerade`,
	} {
		i := strings.Index(s, want)
		if i <= at {
			t.Fatalf("%q is missing or out of order:\n%s", want, s)
		}

		at = i
	}

	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "add" && fields[1] == "rule" {
			flush := "flush chain " + strings.Join(fields[2:5], " ")
			if !strings.Contains(strings.Join(lines[:i], "\n"), flush) {
				t.Errorf("%q is not preceded by %q", line, flush)
			}
		}
	}

	for _, bad := range []string{"fd00::/48", "10.77.0.1/18"} {
		if _, err := HostScript(HostRules{Pool: netip.MustParsePrefix(bad), StorageMark: testStorageMark}); err == nil || !strings.Contains(err.Error(), "not an IPv4 range") {
			t.Errorf("the range %s rendered: %v", bad, err)
		}
	}
}

// RULES ARE IN FORCE ONLY WHEN EVERY CHAIN HOLDS AS MANY AS THE SCRIPT PUTS THERE: a chain
// a flush emptied, or that lost its refusal, refuses nothing, and a listing that cannot
// be read is not a table holding nothing.
func TestRulesAreInForceOnlyWhenEveryChainHoldsThem(t *testing.T) {
	t.Parallel()

	script, err := HostScript(testHostRules(netip.MustParsePrefix("10.77.0.0/18")))
	if err != nil {
		t.Fatal(err)
	}

	rule := func(family, table, chain string) string {
		return `{"rule":{"family":"` + family + `","table":"` + table + `","chain":"` + chain + `"}}`
	}
	whole := []string{
		rule("inet", "billet_workspace", "forward"), rule("inet", "billet_workspace", "forward"),
		rule("inet", "billet_workspace", "forward"), rule("inet", "billet_workspace", "forward"),
		rule("inet", "billet_workspace", "input"), rule("inet", "billet_workspace", "input"),
		rule("inet", "billet_workspace", "input"),
		rule("inet", "billet_workspace", "output"),
		rule("ip", "billet_workspace_nat", "postrouting"),
	}
	// EVERY CHAIN THE TABLES HOLD IS LISTED, with no rules as well as with some, as nft
	// lists them; a test that leaves one out says so.
	chains := []string{}
	for line := range strings.SplitSeq(script, "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[0] == "add" && f[1] == "chain" {
			chains = append(chains, `{"chain":{"family":"`+f[2]+`","table":"`+f[3]+`","name":"`+f[4]+`"}}`)
		}
	}

	listing := func(entries []string) []byte {
		return []byte(`{"nftables":[{"metainfo":{}},` + strings.Join(append(slices.Clone(chains), entries...), ",") +
			`]}`)
	}

	counts, err := ListedRules(listing(whole))
	if err != nil {
		t.Fatal(err)
	}

	if err := counts.Holds(script); err != nil {
		t.Fatalf("the whole ruleset is not in force: %v", err)
	}

	short, err := ListedRules(listing(whole[1:]))
	if err != nil {
		t.Fatal(err)
	}

	if err := short.Holds(script); err == nil || !strings.Contains(err.Error(), "billet_workspace forward holds 3") {
		t.Errorf("a forward chain short of its refusal is in force: %v", err)
	}

	// A CHAIN A FLUSH EMPTIED IS LISTED WITH NO RULES, and is held to its count.
	emptied, err := ListedRules(listing(whole[:len(whole)-1]))
	if err != nil {
		t.Fatal(err)
	}

	if err := emptied.Holds(script); err == nil ||
		!strings.Contains(err.Error(), "billet_workspace_nat postrouting holds 0") {
		t.Errorf("a ruleset whose masquerade chain was emptied is in force: %v", err)
	}

	// A CHAIN DELETED IS NOT LISTED AT ALL, and refuses nothing, whatever it was owed.
	chains = chains[:len(chains)-1]

	gone, err := ListedRules(listing(whole[:len(whole)-1]))
	if err != nil {
		t.Fatal(err)
	}

	if err := gone.Holds(script); err == nil || !strings.Contains(err.Error(), "is not in force") {
		t.Errorf("a ruleset whose masquerade chain is gone is in force: %v", err)
	}

	if _, err := ListedRules([]byte("Error: No such file or directory")); err == nil {
		t.Error("a listing that is not one read as a table")
	}
}

// listedOf is what nft would list of the tables a script makes: every chain it
// declares, and the rules it puts there.
func listedOf(script string) RuleCounts {
	out := ScriptRules(script)

	for line := range strings.SplitSeq(script, "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[0] == "add" && f[1] == "chain" {
			out[strings.Join(f[2:5], " ")] += 0
		}
	}

	return out
}

// A HELD GUEST REACHES NOTHING BEYOND ITS NAMESPACE, ITS RESOLVER AMONG IT (#1070): the
// forward chain, whose policy drops, has no rule letting the guest out, and an open one
// has exactly one; its DHCP and its preview ports are unchanged.
func TestAHeldGuestReachesNothingBeyondItsNamespace(t *testing.T) {
	t.Parallel()

	b := aBinding()
	out := "add rule " + namespaceTable + " forward iifname " + strconv.Quote(b.Guest) + " oifname " +
		strconv.Quote(Uplink) + " accept"

	open, err := NamespaceScript(aBinding())
	if err != nil {
		t.Fatal(err)
	}

	held := aBinding()
	held.Held = true

	closed, err := NamespaceScript(held)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Count(open, out) != 1 {
		t.Errorf("an open guest's rules hold %d ways out, want one:\n%s", strings.Count(open, out), open)
	}

	if strings.Contains(closed, out) || !strings.Contains(closed, "forward { type filter hook forward priority filter; policy drop; }") {
		t.Errorf("a held guest's rules let it out, or do not drop what they do not admit:\n%s", closed)
	}

	// A HELD FORWARD CHAIN IS EMPTY, so its policy drops everything; the other chains are
	// the open ones'.
	heldRules, opened := ScriptRules(closed), ScriptRules(open)
	for chain, n := range opened {
		want := n
		if chain == namespaceTable+" forward" {
			want = 0
		}

		if heldRules[chain] != want {
			t.Errorf("a held guest's %s chain holds %d rules, want %d", chain, heldRules[chain], want)
		}
	}

	if strings.Contains(closed, "forward ct state") {
		t.Errorf("a held guest's forward chain admits an established flow:\n%s", closed)
	}

	for _, kept := range []string{"udp sport 67 udp dport 68", "tcp dport @previews", "udp sport 68 udp dport 67"} {
		if !strings.Contains(closed, kept) {
			t.Errorf("a held guest's rules lost %q", kept)
		}
	}
}

// A LISTING OF THE OPEN RULES IS NOT THE HELD ONES (#1070): a held script declares its
// forward chain and puts no rule in it, so a forward chain that lists the open rules is
// not in force as held, and one that lists none is.
func TestAnOpenListingDoesNotHoldTheHeldRules(t *testing.T) {
	t.Parallel()

	open, err := NamespaceScript(aBinding())
	if err != nil {
		t.Fatal(err)
	}

	b := aBinding()
	b.Held = true

	held, err := NamespaceScript(b)
	if err != nil {
		t.Fatal(err)
	}

	if err := listedOf(open).Holds(held); err == nil || !strings.Contains(err.Error(), "forward") {
		t.Errorf("the open rules held the held script: %v", err)
	}

	if err := listedOf(held).Holds(held); err != nil {
		t.Errorf("the held rules did not hold their own script: %v", err)
	}

	if err := listedOf(held).Holds(open); err == nil {
		t.Error("the held rules held the open script")
	}

	// AN EMPTY FORWARD CHAIN IS HELD ONLY WHILE IT IS THERE: gone, it is no hook at all.
	noForward := listedOf(held)
	delete(noForward, namespaceTable+" forward")

	if err := noForward.Holds(held); err == nil || !strings.Contains(err.Error(), "forward is not in force") {
		t.Errorf("a listing with no forward chain held the held script: %v", err)
	}
}

// A RELEASED GUEST WITH A HOME REACHES ITS GATEWAY'S NFS PORT, where its tunnel listens,
// and nothing else of the namespace's; a held one, or one with no home, does not.
func TestOnlyAReleasedGuestWithAHomeReachesItsTunnel(t *testing.T) {
	t.Parallel()

	b := aBinding()
	home := "add rule " + namespaceTable + " input iifname " + strconv.Quote(b.Guest) + " ip daddr " +
		b.Gateway.Addr().String() + " tcp dport 2049 ct state new accept"

	for name, tc := range map[string]struct {
		home, held, want bool
	}{
		"released with a home": {true, false, true},
		"held with a home":     {true, true, false},
		"released, no home":    {false, false, false},
	} {
		b := aBinding()
		b.Home, b.Held = tc.home, tc.held

		script, err := NamespaceScript(b)
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Count(script, home); got != map[bool]int{true: 1, false: 0}[tc.want] {
			t.Errorf("%s: the script admits its tunnel %d times:\n%s", name, got, script)
		}

		if strings.Count(script, "dport 2049") != strings.Count(script, home) {
			t.Errorf("%s: the script names NFS other than to its gateway:\n%s", name, script)
		}
	}

	// THE PROOF COUNTS IT: a listing without the rule does not hold a home's script.
	b.Home = true

	withHome, err := NamespaceScript(b)
	if err != nil {
		t.Fatal(err)
	}

	without, err := NamespaceScript(aBinding())
	if err != nil {
		t.Fatal(err)
	}

	if err := listedOf(without).Holds(withHome); err == nil || !strings.Contains(err.Error(), "input") {
		t.Errorf("a listing without the home's rule held its script: %v", err)
	}
}

// THE HOST'S RULES REFUSE EVERY NETWORK THE HOST IS ON BESIDE THE INTERNAL RANGES (#1320), each
// once, by the same storage mark; a network that is not IPv4 refuses the rules.
func TestTheHostRulesRefuseTheHostsNetworks(t *testing.T) {
	t.Parallel()

	r := testHostRules(netip.MustParsePrefix("10.77.0.0/18"))
	r.OnLink = []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26"), netip.MustParsePrefix("10.9.0.5/24")}

	s, err := HostScript(r)
	if err != nil {
		t.Fatal(err)
	}

	if want := `forward iifname "bw-*" meta mark != 0xb1e80000 ip daddr { 10.0.0.0/8, 45.12.7.128/26, ` +
		`100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 } counter drop`; !strings.Contains(s, want) {
		t.Errorf("the host's rules do not refuse its networks as %q:\n%s", want, s)
	}

	r.OnLink = []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}
	if _, err := HostScript(r); err == nil || !strings.Contains(err.Error(), "the host's networks") {
		t.Errorf("a host network that is not IPv4 answered %v, want refused", err)
	}
}
