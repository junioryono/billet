package egress

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/workspacenet"
)

const (
	// bridgeTable holds the chains of guests on a bridge port, routedTable those
	// of guests on a routed interface, and natTable the redirect of both. All
	// three are billet's own, so the host role's reload of its guard, which
	// deletes and recreates its tables, never touches them.
	bridgeTable = "bridge billet_egress"
	routedTable = "inet billet_egress_routed"
	natTable    = "ip billet_egress_nat"

	// GuardRuleComment names the rule the host role's guard carries for redirected
	// DNS. A filter hook's drop in one table cannot be overruled from another, and
	// the guard drops every port on the host it does not list, so a redirect only
	// reaches its socket through this rule. Readiness finds it by this comment.
	GuardRuleComment = "billet egress resolver"

	// StorageMark is the mark a guest's rules put on its packets to its storage
	// network on Ceph's ports, and the one thing the host role's guard admits them
	// by (#513): the guard drops every guest packet to an internal address, and a
	// drop in one table cannot be overruled from another. OUTSIDE markBase's range,
	// so it is never read as a guest's DNS mark. The workspace tables #510 adds
	// admit it by this value too, so it does not change.
	StorageMark = uint32(0xb1e80000)

	// StoragePorts are Ceph's ports in nft's syntax, as StoragePort answers them.
	StoragePorts = "3300, 6789, 6800-7568"

	// StorageRuleComment names the guard's rule that admits StorageMark. A guest
	// given a storage network is refused on a host whose guard has no such rule,
	// because its mount would be dropped.
	StorageRuleComment = "billet guest storage"

	// markBase and the guest's slot make the mark on its DNS packets, which is
	// how the bridge family's chain, which can only see the interface, tells the
	// ip family's nat, which can only redirect, whose query this is. Measured
	// reaching it on kernel 7.0 and in a Firecracker guest on 2026-11-04.
	markBase = uint32(0xb1e70000)
	maxSlot  = 0xffff

	// maxAllowed is the set of addresses a listed guest's names answered. A job
	// that fills it has its next new address's query fail.
	maxAllowed = 4096

	nftLimit = 5 * time.Second
)

// Kind is how a guest's interface reaches the host.
type Kind string

const (
	// BridgePort is an interface enslaved to a bridge, a Firecracker tap: its
	// frames are seen by the bridge family, and only there does the input
	// interface name the port rather than the bridge.
	BridgePort Kind = "bridge-port"
	// Routed is an interface the host routes through, a workspace's veth.
	Routed Kind = "routed"
)

func (k Kind) table() string {
	if k == Routed {
		return routedTable
	}

	return bridgeTable
}

// closeLostBound bounds the drop of a live workspace whose rules cannot be written, which runs
// past its caller's cancellation.
const closeLostBound = 15 * time.Second

// keyRe and ifaceRe keep what is rendered into a script to what is safe there:
// the key is an instance's name and the interface a device billet allocated, but
// the rule is the shape, never that the caller is careful.
var (
	keyRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	ifaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
)

// runFunc runs nft with script on its standard input, answering its standard
// output. The error carries what it wrote to standard error.
type runFunc func(ctx context.Context, script string, args ...string) ([]byte, error)

// runNft is the real thing, holding nothing.
func runNft(ctx context.Context, script string, args ...string) ([]byte, error) {
	return execNft(ctx, nftBinary(), nil, script, args...)
}

// execNft runs bin as nft, with script on its standard input; held, when there is one, is
// a descriptor the child inherits and the caller's to close once the child has started,
// which execNft does before it waits.
func execNft(ctx context.Context, bin string, held *os.File, script string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, nftLimit)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = strings.NewReader(script)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if held != nil {
		cmd.ExtraFiles = []*os.File{held}
	}

	err := cmd.Start()

	// THE CHILD HAS ITS OWN COPY ONCE STARTED, and this one would otherwise hold the
	// exclusion past a release.
	if held != nil {
		_ = held.Close()
	}

	if err == nil {
		err = cmd.Wait()
	}

	if err != nil {
		return nil, fmt.Errorf("nft %s: %w: %s", strings.Join(args, " "), err, errorLines(stderr.String()))
	}

	return stdout.Bytes(), nil
}

// mutates says whether an nft invocation loads a script, the only kind that changes the
// kernel's tables.
func mutates(args []string) bool {
	return slices.Contains(args, "-f") && !slices.Contains(args, "-c")
}

// nftBinary is nft on PATH, and where the host role's unit runs it from on a
// host whose service PATH leaves it out.
func nftBinary() string {
	if path, err := exec.LookPath("nft"); err == nil {
		return path
	}

	return "/usr/sbin/nft"
}

// errorLines is what nft wrote of its error, bounded: each line naming one, never a line of the
// script it quotes beneath, nor the marks under that, which can name what a guest is refused, its
// node's own address among it (#1437), as a public guest's list can by the address it leaves out.
func errorLines(s string) string {
	var keep []string

	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, "Error: ") || strings.HasPrefix(line, "nft: ") {
			keep = append(keep, line)
		}
	}

	if len(keep) == 0 && strings.TrimSpace(s) != "" {
		return "(nft named no error)"
	}

	return bounded(strings.Join(keep, "\n"))
}

func bounded(s string) string {
	const limit = 512
	if len(s) > limit {
		return s[:limit] + "..."
	}

	return s
}

// validMark says a mark is one a guest could hold. Zero matters most: it is what every
// packet and connection nobody marked carries, so rules or a deletion naming it reach all
// of them.
func validMark(mark uint32) bool {
	return mark&^uint32(maxSlot) == markBase && mark&maxSlot != 0
}

// absent reports whether an nft listing failed because the object is not there,
// the one failure that is an answer: nft words it so on every exit it has.
func absent(err error) bool {
	if err == nil {
		return false
	}

	// NFT'S OWN WORD FOR AN OBJECT THE KERNEL DOES NOT HAVE, in either form it writes
	// ("Error: No such file or directory", and from a batch "Error: Could not process rule:
	// No such file or directory"), never the same words from a loader that could not start
	// nft at all (exit 127, "error while loading shared libraries"), which asked nothing.
	msg := err.Error()

	return !strings.Contains(msg, "exit status 127") && (strings.Contains(msg, "Error: No such file or directory") ||
		strings.Contains(msg, "Error: Could not process rule: No such file or directory"))
}

// baseScript makes the three tables what they should be, atomically, whatever they hold:
// each base chain holds only the rules here, so flushing it and adding them back in one
// transaction leaves no moment without them, and running it again changes nothing.
//
// A BRIDGE PORT HAS NO BUSINESS AT THE IP LAYER. A frame to a link-local MAC is handed up
// from the port without passing the bridge's prerouting hook, so no guest's chain sees it,
// and it arrives as a packet on the port itself, which no rule of the role's guard names.
// Whether that reaches a socket bound on the gateway was left to the host's rp_filter, and
// for IPv6 to nothing at all. Every frame of a guest's that is meant for the host arrives
// on the bridge's device instead, so anything arriving on the port is refused.
func baseScript() string {
	return baseBridge() + baseRouted() + baseNat()
}

// baseBridge is baseScript's bridge table: a bridge port's dispatch, its cut-off and its replies.
func baseBridge() string {
	return `add table bridge billet_egress
add map bridge billet_egress guests { type ifname : verdict; }
add chain bridge billet_egress prerouting { type filter hook prerouting priority -200; policy accept; }
flush chain bridge billet_egress prerouting
add rule bridge billet_egress prerouting iifname vmap @guests
add map bridge billet_egress ports { type ifname : verdict; }
add chain bridge billet_egress forward { type filter hook forward priority 0; policy accept; }
flush chain bridge billet_egress forward
add rule bridge billet_egress forward iifname vmap @ports
add rule bridge billet_egress forward oifname vmap @ports
add map bridge billet_egress replies { type mark : verdict; }
add chain bridge billet_egress output { type filter hook output priority 0; policy accept; }
flush chain bridge billet_egress output
add rule bridge billet_egress output ct mark vmap @replies
`
}

// baseRouted is baseScript's routed table: a workspace's dispatch and replies, and a bridge port's
// refusal at the IP layer.
func baseRouted() string {
	return `add table inet billet_egress_routed
add map inet billet_egress_routed guests { type ifname : verdict; }
add chain inet billet_egress_routed prerouting { type filter hook prerouting priority -200; policy accept; }
flush chain inet billet_egress_routed prerouting
add rule inet billet_egress_routed prerouting iifname vmap @guests
add map inet billet_egress_routed replies { type mark : verdict; }
add chain inet billet_egress_routed output { type filter hook output priority 0; policy accept; }
flush chain inet billet_egress_routed output
add rule inet billet_egress_routed output ct mark vmap @replies
add set inet billet_egress_routed bridge_ports { type ifname; }
add chain inet billet_egress_routed port_l3 { type filter hook prerouting priority raw; policy accept; }
flush chain inet billet_egress_routed port_l3
add rule inet billet_egress_routed port_l3 iifname @bridge_ports drop
`
}

// baseNat is baseScript's nat table: every guest's DNS redirect and its owner.
func baseNat() string {
	return `add table ip billet_egress_nat
add map ip billet_egress_nat jobs { type mark : verdict; }
add chain ip billet_egress_nat prerouting { type nat hook prerouting priority dstnat - 1; policy accept; }
flush chain ip billet_egress_nat prerouting
add rule ip billet_egress_nat prerouting meta mark vmap @jobs
add map ip billet_egress_nat owners { type mark : verdict; }
add chain ip billet_egress_nat own { type filter hook prerouting priority dstnat + 10; policy accept; }
flush chain ip billet_egress_nat own
add rule ip billet_egress_nat own meta mark vmap @owners
add rule ip billet_egress_nat own ct mark vmap @owners
`
}

// binding is everything a guest's rules are made from.
type binding struct {
	key      string
	iface    string
	kind     Kind
	gateway  netip.Prefix
	mark     uint32
	port     uint16
	listed   bool
	prefixes []netip.Prefix
	// public says prefixes are every public destination (#1320), derived from the host's own
	// networks, so its set is written whole at every install, never added to.
	public bool
	// refuse is what a workspace (Routed) is refused whatever its list or level (#1320): the
	// internal ranges, the host's own networks and the operator's deny list
	// (workspacenet.RefusedRanges).
	refuse []netip.Prefix
	// storage is the storage network the guest reaches on Ceph's ports, marked for
	// the role's guard; nil for none.
	storage []netip.Prefix
	// storageClosed refuses the storage network on Ceph's ports instead of marking
	// it, for a guest whose guard no longer proves it.
	storageClosed bool
	// local is every address this host answers on, with its network.
	local []netip.Prefix
	// err says a workspace's refusal or a public guest's list could not be made from the host's
	// networks: rules written from what is left would refuse less, so none are.
	err error
	// fresh says the rules are a new guest's, not a running one's put back: its list starts
	// from nothing, whatever sets an earlier guest of its key left behind.
	fresh bool
}

// attachScript installs a guest's rules, in one transaction across the tables: the
// guest's chain, its sets and its redirect exist together or not at all. RUN AGAIN IT
// REPAIRS THEM: each chain is flushed as it is made, and a set keeps what is in it.
//
// A LISTED GUEST, FRAME BY FRAME, in this order and no other:
//
//   - ARP, which reaches no further than the bridge.
//   - IPv6 is refused and counted: the bridges carry none, and a guest has no
//     path for it, so this says so rather than leaving it unwatched.
//   - DHCP's broadcast, by its destination: udp port 67 alone would be a way to
//     send a datagram anywhere.
//   - A source address outside the guest's subnet is refused: the resolver answers
//     whoever a query says it is from, so this is what stops a query being a way to
//     have the host send its bytes anywhere.
//   - DNS to the gateway is marked for its redirect, and is the only DNS it gets.
//   - Anything else to the gateway is the host's, and the role's guard judges it
//     by port as it does every guest's. A workspace's (Routed) is refused: the guard
//     judges bridges only, so the host offers a workspace nothing but its resolver,
//     and its other addresses are refused for a workspace too.
//   - DNS to anywhere else is an outside resolver, and refused whatever the list
//     says of its address: a prefix must not be a way around the resolver, and
//     neither may another bridge's dnsmasq, which the guard would admit.
//   - The host's other addresses are its too, and the guard judges those as well:
//     the node's guest cache listens on one address, which a guest on the other
//     bridge reaches across the host.
//   - The guest's own subnet is another guest, reached without passing the guard,
//     so no prefix on a list can open it.
//   - What the guest's names answered and the list's prefixes. Everything else is
//     recorded, counted and refused at once rather than dropped, so a connect
//     fails in milliseconds instead of timing out: TCP's own reset for TCP.
//
// THE LAST RULE IS A DROP, because a reject is defined for what it can answer: what it
// does with a frame of another ethertype is not this package's to leave to chance, and
// falling off this chain is the base chain's accept.
//
// A LISTED GUEST'S PORT IS CUT OFF FROM ITS BRIDGE'S OTHER PORTS. The rules above read
// IP addresses, and a bridge delivers by MAC: a frame to a peer's MAC holding an allowed
// public address would pass them and reach the peer, which could relay it under a
// broader policy. No peer's frame reaches it either. What the host itself sends is not
// held to this: a guest that claims a peer's MAC or address on the bridge can be sent
// what the host meant for that peer (ADR-028).
//
// AN OPEN GUEST'S CHAIN ONLY MARKS DNS, and falls through to the base chain's
// accept.
//
// EVERY GUEST'S DNS CONNECTION NAMES ITS OWNER. The redirect is chosen when a connection
// is created and kept by the connection tracker, which knows nothing of interfaces: a
// guest forging another's source address and port joins that connection, and is sent to
// that guest's resolver under that guest's policy, or to dnsmasq itself if that guest
// has no redirect. So the redirect stamps its own mark on the connection, and a packet
// is dropped unless the mark its interface gave it and its connection's are one.
//
// AND A REPLY GOES OUT THE OWNER'S INTERFACE ONLY. A guest forging a neighbour's source
// address opens a connection of its own whose answers would reach that neighbour with
// the query's bytes in them, which no rule above sees: they leave from the host.
func attachScript(b binding) string {
	var s strings.Builder

	table := b.kind.table()
	line := func(format string, args ...any) { fmt.Fprintf(&s, format+"\n", args...) }
	rule := func(chain, format string, args ...any) {
		line("add rule %s %s_%s %s", table, chain, b.key, fmt.Sprintf(format, args...))
	}
	chainIn := func(in, chain string) {
		line("add chain %s %s_%s", in, chain, b.key)
		line("flush chain %s %s_%s", in, chain, b.key)
	}

	gateway := b.gateway.Addr()
	markDNS := fmt.Sprintf("ip daddr %s meta l4proto { tcp, udp } th dport 53 meta mark set %#x", gateway, b.mark)

	if b.listed {
		line("add set %s allow_%s { type ipv4_addr; size %d; }", table, b.key, maxAllowed)
		line("add set %s cidr_%s { type ipv4_addr; flags interval; auto-merge; }", table, b.key)

		// A NEW GUEST'S LIST ADMITS ONLY WHAT IT NAMES: a set an earlier guest of its key left,
		// by a removal that stopped partway, keeps what that guest's names admitted. A PUBLIC
		// GUEST'S IS WRITTEN WHOLE EVERY TIME, from the host's networks as they are now: a
		// network the host joined since must not stay inside a public range it was not in.
		if b.fresh {
			line("flush set %s allow_%s", table, b.key)
		}

		if b.fresh || b.public {
			line("flush set %s cidr_%s", table, b.key)
		}

		if len(b.prefixes) > 0 {
			elements := make([]string, 0, len(b.prefixes))
			for _, p := range b.prefixes {
				elements = append(elements, p.String())
			}

			line("add element %s cidr_%s { %s }", table, b.key, strings.Join(elements, ", "))
		}

		line("add set %s denied_%s { type ipv4_addr . inet_proto . inet_service; size %d; flags dynamic; counter; }",
			table, b.key, MaxDenied)

		// AND ITS REPORT ONLY WHAT IT WAS REFUSED.
		if b.fresh {
			line("flush set %s denied_%s", table, b.key)
		}
		line("add counter %s denied_c_%s", table, b.key)
		line("add counter %s outside_c_%s", table, b.key)
		line("add counter %s ipv6_c_%s", table, b.key)

		chainIn(table, "deny")
		rule("deny", "ip protocol { tcp, udp } update @denied_%s { ip daddr . ip protocol . th dport }", b.key)
		rule("deny", "counter name denied_c_%s", b.key)
		rule("deny", "ip protocol tcp reject with tcp reset")
		rule("deny", "reject")
		rule("deny", "drop")

		chainIn(table, "job")

		if b.kind == BridgePort {
			rule("job", "ether type arp accept")
			rule("job", "ether type ip6 counter name ipv6_c_%s drop", b.key)
			rule("job", "ip daddr 255.255.255.255 udp dport 67 accept")
		} else {
			rule("job", "meta nfproto ipv6 counter name ipv6_c_%s drop", b.key)
		}

		rule("job", "ip saddr != %s goto deny_%s", b.gateway.Masked(), b.key)
		rule("job", "%s accept", markDNS)

		// BEFORE THE HOST'S OWN ADDRESSES ARE JUDGED, so a monitor or an OSD on this
		// host is reached the way one on another is: by the mark, which the role's
		// guard admits on Ceph's ports to its storage network and nothing else. NEVER
		// THE GUEST'S OWN SUBNET, which a broad storage network can cover: its peers
		// and its gateway stay judged by the rules below, and the guard excludes
		// every guest network the same way.
		if len(b.storage) > 0 {
			nets := make([]string, 0, len(b.storage))
			for _, p := range b.storage {
				nets = append(nets, p.String())
			}

			// CLOSED, IT IS REFUSED HERE, ahead of every accept below: the list and the
			// host's addresses would otherwise reach a daemon the guard no longer keeps
			// apart, whatever that guard now holds.
			// NOT THE LIST'S DENY CHAIN, whose set and counter report a list's refusals:
			// a kernel client retrying its monitors would read as the job's.
			if b.storageClosed {
				rule("job", "ip daddr { %s } ip daddr != %s tcp dport { %s } counter reject with tcp reset",
					strings.Join(nets, ", "), b.gateway.Masked(), StoragePorts)
			} else {
				rule("job", "ip daddr { %s } ip daddr != %s tcp dport { %s } meta mark set %#x accept",
					strings.Join(nets, ", "), b.gateway.Masked(), StoragePorts, StorageMark)
			}
		}

		// A WORKSPACE IS OFFERED NOTHING OF THE HOST'S BUT ITS RESOLVER, and its storage
		// network's daemons by the mark above. A bridge guest's
		// packets to the host are the role's guard's to judge by port, and the guard names
		// bridges: a workspace's veth is no bridge, so nothing would judge them. Its gateway
		// falls to the refusal of its own subnet below, and the host's other addresses are
		// refused here.
		if b.kind == BridgePort {
			rule("job", "ip daddr %s accept", gateway)
		}

		rule("job", "meta l4proto { tcp, udp } th dport 53 counter name outside_c_%s goto deny_%s", b.key, b.key)

		if others := otherAddresses(b); len(others) > 0 {
			verdict := "accept"
			if b.kind == Routed {
				verdict = "goto deny_" + b.key
			}

			rule("job", "ip daddr { %s } %s", strings.Join(others, ", "), verdict)
		}

		rule("job", "ip daddr %s goto deny_%s", b.gateway.Masked(), b.key)

		// A WORKSPACE REACHES NO INTERNAL RANGE, NO NETWORK THE HOST IS ON AND NOTHING THE
		// OPERATOR DENIES, whatever its list names or its level (#1320): the host's own rules drop
		// the internal ranges as the guard does a bridge guest's, and refusing all of them here
		// resets the connect at once and records it as this workspace's refusal. A name the guest
		// resolves to one of them is refused here too, after its list admitted the address.
		if b.kind == Routed {
			// A BINDING WITH NO REFUSAL IS A PROBE'S: install refuses a workspace's that came to
			// none (binding.err), so the internal ranges stand in only for rules nothing runs.
			refuse := b.refuse
			if len(refuse) == 0 {
				for _, raw := range workspacenet.InternalRanges() {
					refuse = append(refuse, netip.MustParsePrefix(raw))
				}
			}

			nets := make([]string, 0, len(refuse))
			for _, p := range refuse {
				nets = append(nets, p.String())
			}

			rule("job", "ip daddr { %s } goto deny_%s", strings.Join(nets, ", "), b.key)
		}

		rule("job", "ip daddr @allow_%s accept", b.key)
		rule("job", "ip daddr @cidr_%s accept", b.key)
		rule("job", "goto deny_%s", b.key)

		if b.kind == BridgePort {
			// A BROADCAST IS A GUEST'S ARP AND DHCP, flooded to every port as a matter
			// of course: only what was aimed at a peer is a refusal worth counting.
			chainIn(table, "fwd")
			rule("fwd", "meta pkttype { broadcast, multicast } drop")
			rule("fwd", "counter name denied_c_%s drop", b.key)
			line(`add element %s ports { "%s" : jump fwd_%s }`, table, b.iface, b.key)
		}
	} else {
		chainIn(table, "job")
		rule("job", "%s", markDNS)
	}

	line(`add element %s guests { "%s" : jump job_%s }`, table, b.iface, b.key)

	if b.kind == BridgePort {
		line(`add element %s bridge_ports { "%s" }`, Routed.table(), b.iface)
	}

	chainIn(natTable, "dns")
	s.WriteString(redirectRules(b.key, b.mark, b.port))
	line("add element %s jobs { %#x : jump dns_%s }", natTable, b.mark, b.key)

	chainIn(natTable, "own")
	line("add rule %s own_%s meta mark != %#x drop", natTable, b.key, b.mark)
	line("add rule %s own_%s ct mark != %#x drop", natTable, b.key, b.mark)
	line("add element %s owners { %#x : jump own_%s }", natTable, b.mark, b.key)

	chainIn(table, "reply")
	rule("reply", `oifname != "%s" drop`, b.iface)
	line("add element %s replies { %#x : jump reply_%s }", table, b.mark, b.key)

	return s.String()
}

// otherAddresses is the host's addresses but the guest's gateway, in rule spelling.
func otherAddresses(b binding) []string {
	out := make([]string, 0, len(b.local))

	for _, p := range b.local {
		if p.Addr() != b.gateway.Addr() {
			out = append(out, p.Addr().String())
		}
	}

	return out
}

// redirectRules send a guest's marked DNS to its socket, naming it the connection's owner.
func redirectRules(key string, mark uint32, port uint16) string {
	return fmt.Sprintf("add rule %[1]s dns_%[2]s udp dport 53 ct mark set %#[3]x redirect to :%[4]d\n"+
		"add rule %[1]s dns_%[2]s tcp dport 53 ct mark set %#[3]x redirect to :%[4]d\n", natTable, key, mark, port)
}

// quarantineScript sends a guest's DNS nowhere, for a guest no resolver here will serve:
// its redirect names a port this process does not hold, which the kernel can give the next
// guest's resolver, whose policy would then answer it. THE OWNER'S CHAIN TOO: a redirect
// is read only when a connection is made, so one the guest holds would go on past it, and
// that chain sees every packet. Attaching it again puts both back.
func quarantineScript(key string, mark uint32) string {
	var s strings.Builder

	for _, c := range []struct{ prefix, element string }{{"dns", "jobs"}, {"own", "owners"}} {
		fmt.Fprintf(&s, "add chain %s %s_%s\n", natTable, c.prefix, key)
		fmt.Fprintf(&s, "flush chain %s %s_%s\n", natTable, c.prefix, key)
		fmt.Fprintf(&s, "add rule %s %s_%s drop\n", natTable, c.prefix, key)
		fmt.Fprintf(&s, "add element %s %s { %#x : jump %s_%s }\n", natTable, c.element, mark, c.prefix, key)
	}

	return s.String()
}

// closedScript gives a guest nothing, for one whose rules this process cannot serve (#1450): it
// needs no mark, no policy and none of the host's networks, so nothing a restore lacked stops it,
// and heldRules.closes proves it by its verdicts. A BRIDGE PORT IS CUT OFF FROM ITS BRIDGE'S OTHER
// PORTS TOO, both ways, as a list's is, and refused at the IP layer. Written as closedParts, each a
// transaction of its own with only the tables it needs, so no refusal of one takes another with it.
func closedScript(key, iface string, kind Kind) string {
	return strings.Join(closedParts(key, iface, kind), "")
}

// closedParts are closedScript's transactions: the drop of everything the guest sends (with a bridge
// port's refusal at the IP layer), then a bridge port's cut-off from its peers, each with the base
// tables it needs and no other.
func closedParts(key, iface string, kind Kind) []string {
	var drop strings.Builder

	table := kind.table()

	if kind == BridgePort {
		drop.WriteString(baseBridge() + baseRouted())
	} else {
		drop.WriteString(baseRouted())
	}

	fmt.Fprintf(&drop, "add chain %s job_%s\n", table, key)
	fmt.Fprintf(&drop, "flush chain %s job_%s\n", table, key)
	fmt.Fprintf(&drop, "add rule %s job_%s drop\n", table, key)
	fmt.Fprintf(&drop, "add element %s guests { \"%s\" : jump job_%s }\n", table, iface, key)

	if kind != BridgePort {
		return []string{drop.String()}
	}

	fmt.Fprintf(&drop, "add element %s bridge_ports { \"%s\" }\n", Routed.table(), iface)

	var cut strings.Builder

	cut.WriteString(baseBridge())
	fmt.Fprintf(&cut, "add chain %s fwd_%s\n", table, key)
	fmt.Fprintf(&cut, "flush chain %s fwd_%s\n", table, key)
	fmt.Fprintf(&cut, "add rule %s fwd_%s drop\n", table, key)
	fmt.Fprintf(&cut, "add element %s ports { \"%s\" : jump fwd_%s }\n", table, iface, key)

	return []string{drop.String(), cut.String()}
}

// dispatch is what the kernel's keyed maps held, when they were read just before a
// guest's removal, that dispatches to that guest's chains: the interfaces whose guests and
// ports elements jump to them, the marks whose replies, jobs and owners elements do, and the
// bridge ports the routed table refuses at the IP layer that no other guest's rules hold.
type dispatch struct {
	guests, ports, bridgePorts []string
	replies, jobs, owners      []uint32
	// othersMarks are the marks an element of a mark map keys for another guest's chain:
	// still in use, so neither freed nor forgotten with this guest's.
	othersMarks []uint32
}

// marks is every mark an element of d is keyed on.
func (d dispatch) marks() []uint32 {
	var out []uint32

	for _, m := range slices.Concat(d.replies, d.jobs, d.owners) {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}

	return out
}

// detachScript removes everything attachScript made for one guest, given what of it d says
// the kernel's keyed maps still hold.
//
// AN ELEMENT IS DELETED ONLY WHEN IT DISPATCHES TO THIS GUEST (#1296): the kernel deletes a
// map's element by its key alone, whatever verdict the delete names (measured on kernel 7.0,
// nft 1.0.9, 2026-12-03: `delete element … { "bt-1" : jump job_b }` deleted an element that
// jumped to job_a), so a delete by interface or by mark would take another guest's dispatch
// that holds the key now. Chains, sets and counters are this guest's by name.
func detachScript(key string, kind Kind, listed bool, d dispatch) string {
	var s strings.Builder

	table := kind.table()

	for _, iface := range d.guests {
		fmt.Fprintf(&s, "delete element %s guests { \"%s\" }\n", table, iface)
	}

	for _, iface := range d.ports {
		fmt.Fprintf(&s, "delete element %s ports { \"%s\" }\n", table, iface)
	}

	for _, iface := range d.bridgePorts {
		fmt.Fprintf(&s, "delete element %s bridge_ports { \"%s\" }\n", Routed.table(), iface)
	}

	for _, mark := range d.replies {
		fmt.Fprintf(&s, "delete element %s replies { %#x }\n", table, mark)
	}

	for _, mark := range d.jobs {
		fmt.Fprintf(&s, "delete element %s jobs { %#x }\n", natTable, mark)
	}

	for _, mark := range d.owners {
		fmt.Fprintf(&s, "delete element %s owners { %#x }\n", natTable, mark)
	}

	fmt.Fprintf(&s, "delete chain %s job_%s\n", table, key)
	fmt.Fprintf(&s, "delete chain %s reply_%s\n", table, key)

	// A PORTS ELEMENT IS A LIST'S, so its chain goes with it whatever else says the guest was
	// open: a flush that stopped partway can leave it beside no deny chain.
	if kind == BridgePort && (listed || len(d.ports) > 0) {
		fmt.Fprintf(&s, "delete chain %s fwd_%s\n", table, key)
	}

	if listed {
		fmt.Fprintf(&s, "delete chain %s deny_%s\n", table, key)

		for _, set := range []string{"allow", "cidr", "denied"} {
			fmt.Fprintf(&s, "delete set %s %s_%s\n", table, set, key)
		}

		for _, counter := range []string{"denied_c", "outside_c", "ipv6_c"} {
			fmt.Fprintf(&s, "delete counter %s %s_%s\n", table, counter, key)
		}
	}

	fmt.Fprintf(&s, "delete chain %s dns_%s\n", natTable, key)
	fmt.Fprintf(&s, "delete chain %s own_%s\n", natTable, key)

	return s.String()
}

func admitScript(key string, kind Kind, addrs []netip.Addr) string {
	elements := make([]string, 0, len(addrs))
	for _, a := range addrs {
		elements = append(elements, a.String())
	}

	return fmt.Sprintf("add element %s allow_%s { %s }\n", kind.table(), key, strings.Join(elements, ", "))
}

// nftDocument is nft's JSON output: a list of single-key objects.
type nftDocument struct {
	Nftables []map[string]json.RawMessage `json:"nftables"`
}

// one returns the only object named kind in a listing.
func one(out []byte, kind string) (json.RawMessage, error) {
	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("egress: read nft's listing: %w", err)
	}

	for _, entry := range doc.Nftables {
		if raw, ok := entry[kind]; ok {
			return raw, nil
		}
	}

	return nil, fmt.Errorf("egress: nft's listing has no %s", kind)
}

func parseCounter(out []byte) (int64, error) {
	raw, err := one(out, "counter")
	if err != nil {
		return 0, err
	}

	var c struct {
		Packets *int64 `json:"packets"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return 0, fmt.Errorf("egress: read nft's counter: %w", err)
	}

	if c.Packets == nil {
		return 0, errors.New("egress: nft's counter has no packet count")
	}

	return *c.Packets, nil
}

// parseDeniedSet reads the kernel's set of refused destinations, most packets
// first. An element this does not read is an error, because a list missing one
// looks complete.
func parseDeniedSet(out []byte) ([]Denied, error) {
	raw, err := one(out, "set")
	if err != nil {
		return nil, err
	}

	var set struct {
		Elem []struct {
			Elem struct {
				Val struct {
					Concat []json.RawMessage `json:"concat"`
				} `json:"val"`
				Counter struct {
					Packets int64 `json:"packets"`
				} `json:"counter"`
			} `json:"elem"`
		} `json:"elem"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, fmt.Errorf("egress: read nft's denied set: %w", err)
	}

	denied := make([]Denied, 0, len(set.Elem))

	for _, e := range set.Elem {
		if len(e.Elem.Val.Concat) != 3 {
			return nil, fmt.Errorf("egress: an element of nft's denied set has %d fields", len(e.Elem.Val.Concat))
		}

		var (
			addr     netip.Addr
			protocol string
			port     uint16
		)

		if err := json.Unmarshal(e.Elem.Val.Concat[0], &addr); err != nil {
			return nil, fmt.Errorf("egress: an address in nft's denied set: %w", err)
		}

		if err := json.Unmarshal(e.Elem.Val.Concat[1], &protocol); err != nil {
			return nil, fmt.Errorf("egress: a protocol in nft's denied set: %w", err)
		}

		if err := json.Unmarshal(e.Elem.Val.Concat[2], &port); err != nil {
			return nil, fmt.Errorf("egress: a port in nft's denied set: %w", err)
		}

		denied = append(denied, Denied{Addr: addr, Protocol: protocol, Port: port, Packets: e.Elem.Counter.Packets})
	}

	slices.SortFunc(denied, func(x, y Denied) int {
		if c := cmp.Compare(y.Packets, x.Packets); c != 0 {
			return c
		}

		if c := x.Addr.Compare(y.Addr); c != 0 {
			return c
		}

		return cmp.Compare(x.Port, y.Port)
	})

	return denied, nil
}

// ruleTable is what one table holds, as far as a guest's enforcement rests on it.
type ruleTable struct {
	// rules counts the rules in each chain.
	rules map[string]int
	// exprs is each chain's rules' statements, in the chain's order, as nft listed them.
	exprs map[string][]json.RawMessage
	// hooks is the hook each base chain is on, and types its type.
	hooks, types map[string]string
	// declared says the listing held the table itself: a listing without it proves nothing of it.
	declared bool
	// maps is each verdict map, element by the raw JSON of its key to the chain it jumps to.
	maps map[string]map[string]string
	// sets is each set's elements, by their raw JSON.
	sets map[string][]string
	// flagged says the table carries flags: a dormant one lists its chains while no hook runs
	// them, and nft 1.0.9 writes that flag in JSON as "ifname" (measured 2026-12-04), so any
	// flag at all is could-not-tell.
	flagged bool
}

// parseRuleTable reads a listing of one table. A table that is not there holds nothing.
func parseRuleTable(out []byte) (ruleTable, error) {
	t := ruleTable{
		rules: map[string]int{}, exprs: map[string][]json.RawMessage{}, hooks: map[string]string{}, types: map[string]string{},
		maps: map[string]map[string]string{}, sets: map[string][]string{},
	}

	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		return t, fmt.Errorf("egress: read nft's listing: %w", err)
	}

	for _, entry := range doc.Nftables {
		if raw, ok := entry["rule"]; ok {
			var r struct {
				Chain string          `json:"chain"`
				Expr  json.RawMessage `json:"expr"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return t, fmt.Errorf("egress: a rule in nft's listing: %w", err)
			}

			t.rules[r.Chain]++
			t.exprs[r.Chain] = append(t.exprs[r.Chain], r.Expr)
		}

		if raw, ok := entry["chain"]; ok {
			var c struct {
				Name string `json:"name"`
				Type string `json:"type"`
				Hook string `json:"hook"`
			}
			if err := json.Unmarshal(raw, &c); err != nil {
				return t, fmt.Errorf("egress: a chain in nft's listing: %w", err)
			}

			if c.Hook != "" {
				t.hooks[c.Name], t.types[c.Name] = c.Hook, c.Type
			}
		}

		if raw, ok := entry["table"]; ok {
			var tbl map[string]json.RawMessage
			if err := json.Unmarshal(raw, &tbl); err != nil {
				return t, fmt.Errorf("egress: a table in nft's listing: %w", err)
			}

			t.declared = true

			if _, ok := tbl["flags"]; ok {
				t.flagged = true
			}
		}

		if raw, ok := entry["map"]; ok {
			var named struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &named); err != nil {
				return t, fmt.Errorf("egress: a map in nft's listing: %w", err)
			}

			elements, err := parseVerdictMap([]byte(`{"nftables":[{"map":` + string(raw) + `}]}`))
			if err != nil {
				return t, err
			}

			t.maps[named.Name] = map[string]string{}
			for _, e := range elements {
				t.maps[named.Name][string(e.key)] = e.target
			}
		}

		if raw, ok := entry["set"]; ok {
			var set struct {
				Name string            `json:"name"`
				Elem []json.RawMessage `json:"elem"`
			}
			if err := json.Unmarshal(raw, &set); err != nil {
				return t, fmt.Errorf("egress: a set in nft's listing: %w", err)
			}

			for _, e := range set.Elem {
				t.sets[set.Name] = append(t.sets[set.Name], string(e))
			}
		}
	}

	return t, nil
}

// heldRules is what the three tables hold.
type heldRules struct {
	bridge, routed, nat ruleTable
}

func (h heldRules) of(table string) ruleTable {
	switch table {
	case BridgePort.table():
		return h.bridge
	case Routed.table():
		return h.routed
	}

	return h.nat
}

// enforces answers whether these tables hold what a listed guest's rules need, from the
// base chains' dispatch to its last rule. EVERY CHAIN HOLDS AS MANY RULES AS ITS RENDERING
// WOULD PUT THERE: a chain that exists and nothing jumps to, that a flush emptied, or that
// has lost the one rule that refuses, refuses nothing. It does not read the rules' text, so
// a rule rewritten in place by hand reads as whole.
func (h heldRules) enforces(b binding) bool {
	for chain, want := range workspacenet.ScriptRules(baseScript() + attachScript(b)) {
		fields := strings.Fields(chain)
		if h.of(fields[0] + " " + fields[1]).rules[fields[2]] != want {
			return false
		}
	}

	guests, nat := h.of(b.kind.table()), h.nat
	name, number := fmt.Sprintf("%q", b.iface), strconv.FormatUint(uint64(b.mark), 10)

	// A TABLE WITH FLAGS ENFORCES NOTHING THAT CAN BE TOLD: a dormant one runs no hook (#1450). NOR
	// DOES A BASE CHAIN OFF ITS HOOK.
	if guests.flagged || nat.flagged || (b.kind == BridgePort && h.routed.flagged) || !h.baseHooked(b.kind) {
		return false
	}

	own := guests.maps["guests"][name] == "job_"+b.key && guests.maps["replies"][number] == "reply_"+b.key &&
		nat.maps["jobs"][number] == "dns_"+b.key && nat.maps["owners"][number] == "own_"+b.key

	if b.kind != BridgePort {
		return own
	}

	return own && guests.maps["ports"][name] == "fwd_"+b.key && slices.Contains(h.routed.sets["bridge_ports"], name)
}

// The statements closedScript and baseScript write that a closed guest rests on, as nft 1.0.9
// lists them on kernel 7.0 (testdata/closed-tables.json, measured 2026-12-04), in the shape
// encoding/json reads them into.
var (
	exprDispatch = []any{vmapOf("iifname", "@guests")}
	exprPortsIn  = []any{vmapOf("iifname", "@ports")}
	exprPortsOut = []any{vmapOf("oifname", "@ports")}
	exprDrop     = []any{map[string]any{"drop": nil}}
	exprPortL3   = []any{
		map[string]any{"match": map[string]any{
			"op": "==", "left": map[string]any{"meta": map[string]any{"key": "iifname"}}, "right": "@bridge_ports",
		}},
		map[string]any{"drop": nil},
	}
)

// vmapOf is a verdict map's dispatch on a packet's interface, as nft lists one.
func vmapOf(key, data string) map[string]any {
	return map[string]any{"vmap": map[string]any{"key": map[string]any{"meta": map[string]any{"key": key}}, "data": data}}
}

// hookedAs answers whether chain is a base chain of type kind on hook.
func (t ruleTable) hookedAs(chain, kind, hook string) bool {
	return t.hooks[chain] == hook && t.types[chain] == kind
}

// chainIs answers whether a chain's rules are exactly want, in order, statement by statement.
func (t ruleTable) chainIs(chain string, want ...any) bool {
	rules := t.exprs[chain]
	if len(rules) != len(want) {
		return false
	}

	for i, raw := range rules {
		var got any
		if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got, want[i]) {
			return false
		}
	}

	return true
}

// closes answers whether these tables prove a guest of key on iface reaches nothing but what
// closedScript leaves it (#1450): its table carries no flags (a dormant table runs no hook), its
// prerouting hook dispatches by interface as baseScript writes it, iface's element jumps to key's
// job chain, and that chain is exactly closedScript's, ending in a drop with nothing beside it. A
// bridge port is also cut off at the bridge's forward hook, both ways, and refused at the IP
// layer. ANY OTHER SHAPE IS NOT PROVED, a rule rewritten by hand among them, and an open routed
// guest's chain, which is one rule too.
func (h heldRules) closes(key, iface string, kind Kind) bool {
	guests := h.of(kind.table())
	name := fmt.Sprintf("%q", iface)

	held := guests.declared && !guests.flagged && guests.hookedAs("prerouting", "filter", "prerouting") &&
		guests.chainIs("prerouting", exprDispatch) &&
		guests.maps["guests"][name] == "job_"+key && guests.chainIs("job_"+key, exprDrop)

	if kind != BridgePort {
		return held
	}

	cutOff := guests.hookedAs("forward", "filter", "forward") && guests.chainIs("forward", exprPortsIn, exprPortsOut) &&
		guests.maps["ports"][name] == "fwd_"+key && guests.chainIs("fwd_"+key, exprDrop)

	return held && cutOff && h.routed.declared && !h.routed.flagged &&
		h.routed.hookedAs("port_l3", "filter", "prerouting") && h.routed.chainIs("port_l3", exprPortL3) &&
		slices.Contains(h.routed.sets["bridge_ports"], name)
}

// closedShape says whether key's job chain in kind's table is a drop alone, closedScript's shape,
// whatever else of its dispatch stands: only this node closes a guest that way.
func (h heldRules) closedShape(key string, kind Kind) bool {
	return h.of(kind.table()).chainIs("job_"+key, exprDrop)
}

// baseHooked says whether the base chains a guest of kind is dispatched by run where baseScript puts
// them: an ordinary chain of the same name holding the same rules sees no traffic.
func (h heldRules) baseHooked(kind Kind) bool {
	routed := h.routed.hookedAs("prerouting", "filter", "prerouting") && h.routed.hookedAs("output", "filter", "output")
	nat := h.nat.hookedAs("prerouting", "nat", "prerouting") && h.nat.hookedAs("own", "filter", "prerouting")

	if kind != BridgePort {
		return routed && nat
	}

	return routed && nat && h.routed.hookedAs("port_l3", "filter", "prerouting") &&
		h.bridge.hookedAs("prerouting", "filter", "prerouting") && h.bridge.hookedAs("forward", "filter", "forward") &&
		h.bridge.hookedAs("output", "filter", "output")
}

// ownPath answers whether these tables hold what one served guest's own enforcement rests on, as
// enforces judges it, by rule counts: its table's dispatch and its element, and its own chains, a
// bridge port's forwarding cut-off among them. Not the nat table's redirect, whose loss sends its DNS
// elsewhere without opening what its sets refuse, and not another guest's chains: whether a guest's
// rules had gone (#1450) is its own, whatever else of the tables was damaged.
func (h heldRules) ownPath(b binding) bool {
	guests := h.of(b.kind.table())
	name := fmt.Sprintf("%q", b.iface)
	want := workspacenet.ScriptRules(baseScript() + attachScript(b))
	table := b.kind.table() + " "

	chains := []string{"prerouting", "job_" + b.key}
	if b.listed {
		chains = append(chains, "deny_"+b.key)
	}

	if b.kind == BridgePort && b.listed {
		chains = append(chains, "forward", "fwd_"+b.key)
	}

	for _, chain := range chains {
		if guests.rules[chain] != want[table+chain] {
			return false
		}
	}

	path := !guests.flagged && guests.hookedAs("prerouting", "filter", "prerouting") &&
		guests.maps["guests"][name] == "job_"+b.key
	if b.kind == BridgePort {
		path = path && !h.routed.flagged && h.routed.hookedAs("port_l3", "filter", "prerouting") &&
			h.routed.rules["port_l3"] == want[routedTable+" port_l3"] &&
			slices.Contains(h.routed.sets["bridge_ports"], name)
	}

	if b.kind == BridgePort && b.listed {
		path = path && guests.hookedAs("forward", "filter", "forward") && guests.maps["ports"][name] == "fwd_"+b.key
	}

	return path
}

// ownGone says whether a served guest's own rules had gone, as these tables hold them: the drop this
// process wrote, when it closed the guest, or the path it last wrote otherwise.
func (h heldRules) ownGone(a *attached) bool {
	if a.closedByUs {
		return !h.ingressClosed(a.Key, a.Interface, a.Kind)
	}

	return !h.ownPath(a.installed)
}

// ingressOpen says whether what key's guest sends on iface falls through to the base chain's accept:
// its table not there or flagged, its prerouting hook gone or not dispatching, iface's element not
// jumping to its job chain, or that chain empty. A chain holding its list's rules, or this node's drop,
// holds; so whether a closed guest ran open is this, never whether its drop was written yet.
func (h heldRules) ingressOpen(key, iface string, kind Kind) bool {
	guests := h.of(kind.table())

	return !guests.declared || guests.flagged || !guests.hookedAs("prerouting", "filter", "prerouting") ||
		guests.rules["prerouting"] == 0 || guests.maps["guests"][fmt.Sprintf("%q", iface)] != "job_"+key ||
		guests.rules["job_"+key] == 0
}

// ingressClosed says whether everything key's guest sends on iface reaches closedScript's drop: its
// table declared, with no flags, its prerouting hook dispatching by interface, iface's element
// jumping to its job chain, and that chain a drop alone. What it was cut off from is not asked: a
// guest that sends nothing reaches nothing, so this is what says whether a closed guest ran open.
func (h heldRules) ingressClosed(key, iface string, kind Kind) bool {
	guests := h.of(kind.table())

	return guests.declared && !guests.flagged && guests.hookedAs("prerouting", "filter", "prerouting") &&
		guests.chainIs("prerouting", exprDispatch) &&
		guests.maps["guests"][fmt.Sprintf("%q", iface)] == "job_"+key && guests.chainIs("job_"+key, exprDrop)
}

// mapElement is one element of a verdict map: a key and the chain it jumps to.
type mapElement struct {
	key    json.RawMessage
	target string
}

func parseVerdictMap(out []byte) ([]mapElement, error) {
	raw, err := one(out, "map")
	if err != nil {
		return nil, err
	}

	var m struct {
		Elem [][]json.RawMessage `json:"elem"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("egress: read nft's map: %w", err)
	}

	elements := make([]mapElement, 0, len(m.Elem))

	for _, e := range m.Elem {
		if len(e) != 2 {
			return nil, fmt.Errorf("egress: an element of nft's map has %d fields", len(e))
		}

		var verdict struct {
			Jump struct {
				Target string `json:"target"`
			} `json:"jump"`
		}
		if err := json.Unmarshal(e[1], &verdict); err != nil {
			return nil, fmt.Errorf("egress: a verdict in nft's map: %w", err)
		}

		elements = append(elements, mapElement{key: e[0], target: verdict.Jump.Target})
	}

	return elements, nil
}
