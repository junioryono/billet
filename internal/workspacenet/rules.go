package workspacenet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The tables this package keeps. The host's two are billet's own, so the host role's
// reload of its guard, which deletes and recreates its tables, never touches them; the
// namespace's is the only table in a namespace nothing else configures.
const (
	hostTable      = "inet billet_workspace"
	hostNATTable   = "ip billet_workspace_nat"
	namespaceTable = "inet billet_ws"
)

// internalRanges are the IPv4 ranges no workspace opens a connection into: private
// (RFC 1918), shared (RFC 6598) and link-local, where a cloud's metadata service is. They
// are the host role's own defaults for what its guard refuses a bridge guest
// (billet_guest_denied_ipv4); an operator's change to that variable does not reach a
// workspace, which these rules judge. IPv6 never leaves a workspace at all.
var internalRanges = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}

// InternalRanges is internalRanges for the egress package, which refuses them in a
// workspace's own chain too. A copy, so a caller cannot change what the host refuses.
func InternalRanges() []string { return slices.Clone(internalRanges) }

// HostRules is what the host's rules around every workspace are made from.
type HostRules struct {
	// Pool is node.firecracker.workspace_network.
	Pool netip.Prefix
	// StorageMark is the egress package's StorageMark, given because this package imports
	// none of billet's but config.
	StorageMark uint32
	// GuestNets are the node's bridges' subnets, which no workspace enters.
	GuestNets []netip.Prefix
	// OnLink is every network the host is on, its interfaces' and its link routes', refused
	// beside the internal ranges (#1320): a workspace's own chain refuses them too, but these
	// hold while that chain does not, a recovery that left it open among them.
	OnLink []netip.Prefix
}

// ifaceRe keeps what is rendered into a script to what is safe there: a device name
// billet chose, checked against a shape rather than trusted to be careful.
var ifaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

// Binding is what a workspace's namespace's rules are made from.
type Binding struct {
	// Guest is the guest's tap inside the namespace.
	Guest string
	// Gateway is the guest's gateway and its subnet, the golden's, which the tap
	// carries: the guest resumes with its routes pointing at it.
	Gateway netip.Prefix
	// Resolver is the host's end of the veth, where the guest's DNS to its gateway is
	// sent: the egress package's resolver for this workspace answers there.
	Resolver netip.Addr
	// PreviewPorts are the guest's TCP ports a connection the node opens may reach.
	PreviewPorts []uint16
	// Held keeps the guest from everything beyond its namespace, its resolver among it:
	// a restored fork before it is proved unique and released runs its golden's services,
	// and nothing of them reaches anywhere (#938, #1070). Its DHCP and the node's
	// connections to its preview ports are inside the namespace, and are unchanged.
	Held bool
	// Home admits the guest's NFS to its gateway's HomePort, where the node's tunnel to its
	// owner's EFS home listens (#1178), and only once it is released: a held fork's
	// golden services reach no home.
	Home bool
}

// HomePort is where a workspace's guest mounts its EFS home, on its gateway.
const HomePort = 2049

// Check refuses a binding that would not render into the rules it names.
func (b Binding) Check() error {
	switch {
	case !ifaceRe.MatchString(b.Guest):
		return fmt.Errorf("workspacenet: %q cannot name a guest's device", b.Guest)
	case !b.Gateway.IsValid() || !b.Gateway.Addr().Is4() || b.Gateway.Bits() >= 31:
		return fmt.Errorf("workspacenet: %s is not an IPv4 gateway with room for a guest", b.Gateway)
	case !b.Resolver.IsValid() || !b.Resolver.Is4():
		return fmt.Errorf("workspacenet: %s is not an IPv4 resolver", b.Resolver)
	case slices.Contains(b.PreviewPorts, 0):
		return errors.New("workspacenet: preview port 0")
	}

	return nil
}

// NamespaceScript is the namespace's rules, in one transaction over a table that holds
// nothing else. RUN AGAIN IT REPAIRS THEM: the table is flushed first, which empties
// every chain and set it holds, and a set and its chains are then made what they
// should be.
//
// WHAT ENTERS AND LEAVES THE GUEST'S TAP, in this order:
//
//   - DNS the guest sends its gateway goes to the host's end of the veth, where its
//     resolver answers: the gateway is the golden's, which nothing in the namespace
//     serves.
//   - What the guest sends anywhere else leaves through the veth, under the address
//     of the namespace's end, and the host's rules on that veth decide where it may go.
//   - Nothing new reaches the guest through the veth: only replies to what it sent.
//   - The namespace itself answers the guest's DHCP and nothing else it sends there, but
//     for a released guest's NFS to its gateway when it has a home, which the node's
//     tunnel listens for.
//   - A connection opened in the namespace (the node's, which alone can enter it)
//     reaches the guest only on a preview port, and the namespace's DHCP replies
//     reach it; every other new connection toward the guest is dropped.
//
// IPv6 IS OFF IN THE NAMESPACE, and the forward and input chains drop what they do not
// admit whatever its family, so nothing here depends on that.
func NamespaceScript(b Binding) (string, error) {
	if err := b.Check(); err != nil {
		return "", err
	}

	var s strings.Builder

	line := func(format string, args ...any) { fmt.Fprintf(&s, format+"\n", args...) }
	rule := func(chain, format string, args ...any) {
		line("add rule %s %s %s", namespaceTable, chain, fmt.Sprintf(format, args...))
	}
	guest := strconv.Quote(b.Guest)
	uplink := strconv.Quote(Uplink)

	line("add table %s", namespaceTable)
	line("flush table %s", namespaceTable)
	line("add set %s previews { type inet_service; }", namespaceTable)

	if len(b.PreviewPorts) > 0 {
		ports := make([]string, 0, len(b.PreviewPorts))
		for _, p := range b.PreviewPorts {
			ports = append(ports, strconv.Itoa(int(p)))
		}

		line("add element %s previews { %s }", namespaceTable, strings.Join(ports, ", "))
	}

	line("add chain %s prerouting { type nat hook prerouting priority dstnat; policy accept; }", namespaceTable)
	rule("prerouting", "iifname %s ip daddr %s meta l4proto { tcp, udp } th dport 53 dnat ip to %s:53",
		guest, b.Gateway.Addr(), b.Resolver)

	line("add chain %s postrouting { type nat hook postrouting priority srcnat; policy accept; }", namespaceTable)
	rule("postrouting", "oifname %s masquerade", uplink)

	line("add chain %s forward { type filter hook forward priority filter; policy drop; }", namespaceTable)
	// THE GUEST'S ONLY WAY OUT, ITS RESOLVER'S INCLUDED, and none while it is held: not
	// even a flow a namespace's earlier rules admitted.
	if !b.Held {
		rule("forward", "ct state established,related accept")
		rule("forward", "iifname %s oifname %s accept", guest, uplink)
	}

	line("add chain %s input { type filter hook input priority filter; policy drop; }", namespaceTable)
	rule("input", `iifname "lo" accept`)
	rule("input", "ct state established,related accept")
	rule("input", "iifname %s udp sport 68 udp dport 67 accept", guest)

	// ITS HOME, TO THE TUNNEL'S LISTENER ON THE GATEWAY, and nothing else of the namespace;
	// the tunnel takes only a reserved source port, which only root in the guest binds.
	if b.Home && !b.Held {
		rule("input", "iifname %s ip daddr %s tcp dport %d ct state new accept", guest, b.Gateway.Addr(), HomePort)
	}

	line("add chain %s output { type filter hook output priority filter; policy accept; }", namespaceTable)
	// COUNTED, AND FIRST, so the namespace says whether its guest has been answered: the
	// reply to a renewal sent to the gateway is an established connection's, which the
	// next rule would otherwise take uncounted (measured with a real fork, 2026-11-30).
	rule("output", "oifname %s udp sport 67 udp dport 68 counter accept", guest)
	rule("output", "oifname %s ct state established,related accept", guest)
	rule("output", "oifname %s tcp dport @previews ct state new accept", guest)
	rule("output", "oifname %s drop", guest)

	return s.String(), nil
}

// HostScript is the host's rules around every workspace, in one transaction: each base
// chain holds only the rules here, so flushing it and adding them back leaves no moment
// without them, and running it again changes nothing but its counters, which start again
// from zero: the node runs it at every workspace launch and every sweep with one running,
// so a count read from them is a count since the last of those, never a total.
//
// THE HOST REFUSES EVERY NEW CONNECTION TOWARD A WORKSPACE, from another workspace, from
// the physical network and from the host's own processes alike: a workspace is reached
// only by a connection opened inside its own namespace. A workspace reaches the host only
// through its resolver, whose redirect the egress package makes; and what leaves for
// anywhere else leaves under the host's address.
//
// AND NO WORKSPACE SENDS A PACKET INTO AN INTERNAL RANGE, whatever its list names: the
// host role's guard refuses a bridge guest's forwarded packets to them whatever its list
// says, and the guard judges bridges, not a veth, so these rules refuse them for a
// workspace (internalRanges). EVERY PACKET, NOT ONLY A NEW CONNECTION'S: one opened
// before these rules were in force, by an earlier build or after a flush, is ended by
// them too. Nothing a workspace needs goes there: its resolver is the host's input, its
// DHCP and the relay are inside its namespace, and nothing internal opens one toward it.
//
// BUT ITS STORAGE NETWORK, by storageMark (the egress package's StorageMark, given here
// because this package imports none of billet's but config): the guest's own chain sets
// it only on a packet to its storage network on Ceph's ports, and a guest cannot set a
// packet's mark. Such a packet passes the internal ranges' refusal, and reaches a daemon
// on this host past the input chain's, but never one in guestNets or the range.
//
// THE MASQUERADE IS KEYED ON THE RANGE, and a workspace's veth is never its way out.
func HostScript(r HostRules) (string, error) {
	pool, storageMark, guestNets := r.Pool, r.StorageMark, r.GuestNets

	if !pool.IsValid() || !pool.Addr().Is4() || pool.Masked() != pool {
		return "", fmt.Errorf("workspacenet: %s is not an IPv4 range", pool)
	}

	// EVERY GUEST NETWORK, the range and the node's bridges, which no packet from a
	// workspace enters, the storage mark's included: a storage network wide enough to
	// cover one would otherwise carry a workspace to a job's guest or to another
	// workspace's veth on Ceph's ports, and the role's guard, which excludes them for a
	// bridge guest, judges no veth.
	guests := []string{pool.String()}

	for _, n := range guestNets {
		if !n.IsValid() || !n.Addr().Is4() {
			return "", fmt.Errorf("workspacenet: %s is not an IPv4 guest network", n)
		}

		guests = append(guests, n.Masked().String())
	}

	// THE INTERNAL RANGES AND EVERY NETWORK THE HOST IS ON, each once: a public LAN is the host's
	// neighbours, not the internet, and this holds whatever a workspace's own chain does.
	refused, err := RefusedRanges(r.OnLink, nil)
	if err != nil {
		return "", fmt.Errorf("workspacenet: the host's networks: %w", err)
	}

	refusedSet := make([]string, 0, len(refused))
	for _, p := range refused {
		refusedSet = append(refusedSet, p.String())
	}

	guestSet := strings.Join(guests, ", ")
	links := strconv.Quote(LinkPrefix + "*")

	var s strings.Builder

	line := func(format string, args ...any) { fmt.Fprintf(&s, format+"\n", args...) }
	chain := func(table, name, spec string) {
		line("add chain %s %s { %s }", table, name, spec)
		line("flush chain %s %s", table, name)
	}

	line("add table %s", hostTable)
	chain(hostTable, "forward", "type filter hook forward priority filter; policy accept;")
	line("add rule %s forward iifname %s oifname %s counter drop", hostTable, links, links)
	line("add rule %s forward oifname %s ct state new counter drop", hostTable, links)
	line("add rule %s forward iifname %s ip daddr { %s } counter drop", hostTable, links, guestSet)
	line("add rule %s forward iifname %s meta mark != %#x ip daddr { %s } counter drop", hostTable, links,
		storageMark, strings.Join(refusedSet, ", "))
	chain(hostTable, "input", "type filter hook input priority filter; policy accept;")
	line("add rule %s input iifname %s ct status dnat ct original proto-dst 53 accept", hostTable, links)
	line("add rule %s input iifname %s meta mark %#x ip daddr != { %s } accept", hostTable, links, storageMark,
		guestSet)
	line("add rule %s input iifname %s counter drop", hostTable, links)
	chain(hostTable, "output", "type filter hook output priority filter; policy accept;")
	line("add rule %s output oifname %s ct state new counter drop", hostTable, links)
	line("add table %s", hostNATTable)
	chain(hostNATTable, "postrouting", "type nat hook postrouting priority srcnat; policy accept;")
	line("add rule %s postrouting ip saddr %s oifname != %s masquerade", hostNATTable, pool, links)

	return s.String(), nil
}

// HostTables are the tables HostScript makes, written family name, for listing them.
func HostTables() []string { return []string{hostTable, hostNATTable} }

// NamespaceTables is the table NamespaceScript makes, for listing it.
func NamespaceTables() []string { return []string{namespaceTable} }

// RuleCounts is how many rules each chain holds, keyed "family table chain".
type RuleCounts map[string]int

// ScriptRules is how many rules a script puts in each chain. THE ONE COUNT: the egress
// package proves a guest's rules in force by it too.
func ScriptRules(script string) RuleCounts {
	out := RuleCounts{}

	for line := range strings.SplitSeq(script, "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "add" && fields[1] == "rule" {
			out[strings.Join(fields[2:5], " ")]++
		}
	}

	return out
}

// ListedRules is how many rules each chain of a table nft listed (`nft -j list table`)
// holds. A listing this cannot read is an error, never a table holding nothing.
func ListedRules(listing []byte) (RuleCounts, error) {
	var doc struct {
		Nftables []map[string]json.RawMessage `json:"nftables"`
	}

	if err := json.Unmarshal(listing, &doc); err != nil {
		return nil, fmt.Errorf("workspacenet: read nft's listing: %w", err)
	}

	out := RuleCounts{}

	for _, entry := range doc.Nftables {
		// A CHAIN IS LISTED WITH NO RULES AS WELL AS WITH SOME, and a declared chain
		// missing from the listing refuses nothing (Holds).
		if raw, ok := entry["chain"]; ok {
			var c struct {
				Family string `json:"family"`
				Table  string `json:"table"`
				Name   string `json:"name"`
			}

			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, fmt.Errorf("workspacenet: a chain in nft's listing: %w", err)
			}

			out[c.Family+" "+c.Table+" "+c.Name] += 0

			continue
		}

		raw, ok := entry["rule"]
		if !ok {
			continue
		}

		var r struct {
			Family string `json:"family"`
			Table  string `json:"table"`
			Chain  string `json:"chain"`
		}

		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("workspacenet: a rule in nft's listing: %w", err)
		}

		out[r.Family+" "+r.Table+" "+r.Chain]++
	}

	return out, nil
}

// Holds says whether what was listed holds every rule script makes, chain by chain:
// nil, or which chain does not. A chain that a flush emptied, or that lost the rule
// that refuses, refuses nothing, so a count short of the script's is not in force; and
// a chain the script declares with no rule must list none, since a held namespace's
// forward chain is empty and the open one's rules listed there are not it. It does not
// read the rules' text or a chain's policy, so a rule or a policy rewritten in place by
// hand reads as whole.
func (listed RuleCounts) Holds(script string) error {
	want := ScriptRules(script)

	for line := range strings.SplitSeq(script, "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "add" && fields[1] == "chain" {
			chain := strings.Join(fields[2:5], " ")
			if want[chain] == 0 {
				want[chain] = 0
			}

			// A DECLARED CHAIN NOT LISTED AT ALL is no hook: a forward chain gone lets
			// everything through, whatever count it was owed.
			if _, listedChain := listed[chain]; !listedChain {
				return fmt.Errorf("workspacenet: chain %s is not in force", chain)
			}
		}
	}

	chains := make([]string, 0, len(want))
	for chain := range want {
		chains = append(chains, chain)
	}

	slices.Sort(chains)

	for _, chain := range chains {
		if got := listed[chain]; got != want[chain] {
			return fmt.Errorf("workspacenet: chain %s holds %d rules, and is in force with %d", chain, got, want[chain])
		}
	}

	return nil
}
