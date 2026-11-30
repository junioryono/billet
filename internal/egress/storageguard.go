package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/workspacenet"
)

// StorageUnmarkedComment names the guard's rule that drops a guest's unmarked
// packets to the storage network ahead of the accept of established flows.
const StorageUnmarkedComment = "billet guest storage unmarked"

// WorkspaceStorageUnmarkedComment names the guard's rule that drops unmarked packets
// from every workspace's veth to the storage network (#510), which no other rule of
// the guard judges.
const WorkspaceStorageUnmarkedComment = "billet workspace storage unmarked"

// workspaceLinks is the guard's match of every workspace's veth.
const workspaceLinks = workspacenet.LinkPrefix + "*"

// checkStorageGuard answers whether the host role's guard admits this guest's
// storage network and nothing it must not. In both chains a guest's storage packets
// cross (forward, to a daemon on another host, and input, to one on this host): the
// whole storage rule, the mark, @storage_v4, an exclusion covering guestNet and an
// accept. In forward: the whole drop of unmarked storage traffic, narrowed by
// nothing, ahead of every rule that could let a packet on, the accept of
// established flows among them. And a storage_v4 set covering every prefix of the network. A
// guard short of any of them would drop the guest's mounts, let it reach another
// guest, or pass it on another guest's storage connection, so it is refused, and
// could-not-tell refuses too.
//
// THE RULES ARE READ, NOT ONLY THEIR COMMENTS: a guard converged with an older
// collection carries the comment and lacks what a newer one added.
//
// A ROUTED GUEST IS JUDGED BY THE GUARD'S DROP FOR EVERY VETH
// (checkWorkspaceStorageGuard), never by these rules, which match only the guard's
// guest interfaces and whose exclusions no veth's /30 is in.
//
// GUESTS ARE THE NODE'S GUEST NETWORKS AS ITS BRIDGES' OWN ADDRESSES SAY, never as the
// guard says: the unmarked drop may exempt part of a storage network only where that
// part is one of them, since an exclusion the storage rule merely shares proves nothing
// of what is behind it.
func checkStorageGuard(ctx context.Context, run runFunc, kind Kind, storage []netip.Prefix,
	guestNet netip.Prefix, guests []netip.Prefix,
) error {
	if kind == Routed {
		return checkWorkspaceStorageGuard(ctx, run, storage)
	}

	doc, g, err := readGuardTable(ctx, run)
	if err != nil {
		return err
	}

	if g.flagged {
		return errGuardFlagged
	}

	for _, chain := range []string{"input", "forward"} {
		// ONLY A CHAIN THE KERNEL HOOKS FILTERS: a regular chain of the name, or one
		// hooked elsewhere, holds the rules and filters nothing.
		if !g.hooked[chain] {
			return fmt.Errorf("egress: the host role's guest firewall has no chain %[1]s of type filter on the "+
				"%[1]s hook, so its storage rules filter nothing; converge the host with the collection from this "+
				"release", chain)
		}

		rules, err := rulesIn(doc, chain)
		if err != nil {
			return fmt.Errorf("egress: the host role's guest firewall chain %s could not be read: %w", chain, err)
		}

		admit := slices.IndexFunc(rules, func(r guardRule) bool { return r.admitsStorage(guestNet) })
		if admit < 0 {
			return fmt.Errorf("egress: the host role's guest firewall chain %s has no rule %q that admits the "+
				"storage mark to the storage network and not to %s, so a guest's storage traffic would be dropped "+
				"or reach another guest; set node.ceph.homes.public_network in billet_config and converge the "+
				"host with the collection from this release", chain, StorageRuleComment, guestNet)
		}

		if chain == "forward" && !unmarkedDroppedFirst(rules, storage, rules[admit].excluded,
			append([]netip.Prefix{guestNet}, guests...)) {
			return fmt.Errorf("egress: the host role's guest firewall chain forward does not drop all unmarked "+
				"storage traffic (%q) before a rule that accepts, so a guest could pass on another guest's storage "+
				"connection; converge the host with the collection from this release", StorageUnmarkedComment)
		}
	}

	if !g.found {
		return errors.New("egress: the host role's guard holds no storage network (set storage_v4), so this " +
			"guest's storage traffic would be dropped; converge the host with the node's " +
			"node.ceph.homes.public_network")
	}

	for _, p := range storage {
		if !slices.ContainsFunc(g.held, func(iv interval) bool { return iv.covers(p) }) {
			return fmt.Errorf("egress: the host role's guard admits no storage network covering %s, so this "+
				"guest's storage traffic there would be dropped; converge the host with the node's "+
				"node.ceph.homes.public_network", p)
		}
	}

	return nil
}

// errGuardFlagged is a guard table carrying a flag, which may switch every rule in it
// off (dormant).
var errGuardFlagged = errors.New("egress: the host role's guest firewall table carries flags, which may switch " +
	"its rules off (dormant), so whether it keeps a guest to its storage network is not known; converge the " +
	"host with the collection from this release")

// readGuardTable reads the guard's table in one listing, so its chains, rules and set
// are read as one transaction wrote them. A table that cannot be listed is
// could-not-tell, never no storage network: nft answers a missing table and a missing
// set alike (nftables 1.0.9, 2026-11-30).
func readGuardTable(ctx context.Context, run runFunc) (nftDocument, guardTable, error) {
	out, err := run(ctx, "", "-j", "list", "table", "inet", "billet_guard")
	if err != nil {
		return nftDocument{}, guardTable{}, fmt.Errorf("egress: could not read the host role's guest firewall "+
			"(table inet billet_guard), so whether it keeps a guest to its storage network is not known: %w", err)
	}

	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		return nftDocument{}, guardTable{}, fmt.Errorf("egress: the host role's guest firewall could not be "+
			"read: %w", err)
	}

	g, err := guardTableStorage(doc)

	return doc, g, err
}

// guardRule is one rule of a guard chain, as far as the storage checks read it.
type guardRule struct {
	comment string
	// markEq and markNe are a match of the mark equal, and unequal, to StorageMark.
	markEq, markNe bool
	// iface is the interface match: the guard's set of guest interfaces, or every
	// workspace's veth.
	iface string
	// inSet is a match of the destination in @storage_v4.
	inSet bool
	// excluded is what a match of the destination unequal to excludes.
	excluded []interval
	// ports is a match of the destination port that covers every one of StoragePorts.
	ports bool
	// unread is anything else the rule matches or does: an interface other than the
	// guard's set of guest interfaces, a narrower port match, a connection's state.
	unread bool
	// passes is a verdict that can let a packet on: accept, jump, goto, return (a base
	// chain's return is its policy, accept), a verdict map, or anything billet does
	// not read, which may be one.
	accept, passes, drops bool
}

// admitsStorage answers whether r is the whole storage rule, its exclusion covering
// guestNet. What else it matches only narrows what it admits.
func (r guardRule) admitsStorage(guestNet netip.Prefix) bool {
	return r.comment == StorageRuleComment && r.iface == "@guest_ifaces" && r.markEq && r.inSet && r.accept &&
		slices.ContainsFunc(r.excluded, func(iv interval) bool { return iv.covers(guestNet) })
}

// dropsUnmarked answers whether r is the whole drop of unmarked storage traffic:
// the mark unequal, @storage_v4, every storage port, a drop, and nothing else that
// narrows it, since a restriction (a connection's state, one interface) is traffic
// it lets past. ITS EXCLUSIONS ARE THE GUEST NETWORKS': each one the storage rule
// excludes too (guests), and none the whole of a storage network, which would exempt
// that network's daemons from the drop.
func (r guardRule) dropsUnmarked(storage []netip.Prefix, shared []interval, guests []netip.Prefix) bool {
	if r.comment != StorageUnmarkedComment || r.iface != "@guest_ifaces" || !r.markNe || !r.inSet || !r.ports ||
		!r.drops || r.unread || r.passes {
		return false
	}

	for _, iv := range r.excluded {
		if !slices.ContainsFunc(shared, func(g interval) bool { return g.holds(iv) }) {
			return false
		}

		// ONE REACHING INTO A STORAGE NETWORK IS A GUEST NETWORK THE NODE READ ITSELF, or
		// it exempts storage daemons behind it from the drop.
		if slices.ContainsFunc(storage, iv.overlaps) &&
			!slices.ContainsFunc(guests, func(g netip.Prefix) bool { return intervalOf(g).holds(iv) }) {
			return false
		}
	}

	// TOGETHER, NOT ONE BY ONE: two exclusions that each cover half a storage network
	// exempt all of it, so their union is what must cover none of it.
	for _, iv := range union(r.excluded) {
		if slices.ContainsFunc(storage, iv.covers) {
			return false
		}
	}

	return true
}

// union is intervals merged where they overlap or meet, in address order.
func union(intervals []interval) []interval {
	sorted := slices.Clone(intervals)
	slices.SortFunc(sorted, func(a, b interval) int { return a.first.Compare(b.first) })

	var merged []interval

	for _, iv := range sorted {
		if n := len(merged); n > 0 {
			last := &merged[n-1]
			next := last.last.Next()

			// MEETING IS OVERLAPPING: the interval after last starts at the next address,
			// and nothing follows the last address there is (Next is invalid there).
			if !next.IsValid() || iv.first.Compare(next) <= 0 {
				if iv.last.Compare(last.last) > 0 {
					last.last = iv.last
				}

				continue
			}
		}

		merged = append(merged, iv)
	}

	return merged
}

// dropsWorkspaceUnmarked answers whether r is the whole drop of unmarked storage
// traffic from every workspace's veth: the veths, the mark unequal, @storage_v4, every
// storage port, a drop, and nothing that narrows it. Nothing is excluded: a workspace's
// own namespace rules keep it off every guest network.
func (r guardRule) dropsWorkspaceUnmarked() bool {
	return r.comment == WorkspaceStorageUnmarkedComment && r.iface == workspaceLinks && r.markNe && r.inSet &&
		r.ports && r.drops && !r.unread && !r.passes && len(r.excluded) == 0
}

// CheckWorkspaceStorage answers whether the host role's guard keeps every workspace's
// veth off the storage network but by its own mark (checkWorkspaceStorageGuard); the
// host's rules around workspaces are refused while it cannot say so.
func (h *Host) CheckWorkspaceStorage(ctx context.Context) error {
	return checkWorkspaceStorageGuard(ctx, h.nft, nil)
}

// checkWorkspaceStorageGuard answers it from one listing of the guard's table, so the
// set and the rules are read as one transaction wrote them. No storage_v4 set is no
// storage network, and nothing to keep a workspace from; a set is proved only by the
// whole drop of unmarked traffic from every veth to it in forward, ahead of any rule
// that could let a packet on, where the established flows a forged packet would join
// are accepted; and storage, a workspace's own network, must be covered by the set.
// A table that cannot be read is could-not-tell, never no storage network: nft
// answers a missing table and a missing set alike (nftables 1.0.9, 2026-11-30).
func checkWorkspaceStorageGuard(ctx context.Context, run runFunc, storage []netip.Prefix) error {
	doc, g, err := readGuardTable(ctx, run)
	if err != nil {
		return err
	}

	held, found := g.held, g.found

	if !found {
		if len(storage) > 0 {
			return errors.New("egress: the host role's guard holds no storage network, so this workspace's storage " +
				"traffic there would not be kept to it; converge the host with the node's " +
				"node.ceph.homes.public_network")
		}

		return nil
	}

	// THE DROP FILTERS ONLY IN A CHAIN THE KERNEL HOOKS: a regular chain named forward, one
	// hooked elsewhere, or a table switched off (dormant) holds the rule and filters
	// nothing.
	if !g.hooked["forward"] {
		return fmt.Errorf("egress: the host role's guest firewall has no chain forward of type filter on the "+
			"forward hook, so its drop of unmarked storage traffic from a workspace's veth (%q) filters nothing; "+
			"converge the host with the collection from this release", WorkspaceStorageUnmarkedComment)
	}

	if g.flagged {
		return errGuardFlagged
	}

	rules, err := rulesIn(doc, "forward")
	if err != nil {
		return fmt.Errorf("egress: the host role's guest firewall chain forward could not be read: %w", err)
	}

	if !workspaceUnmarkedDroppedFirst(rules) {
		return fmt.Errorf("egress: the host role's guest firewall chain forward does not drop all unmarked "+
			"storage traffic from a workspace's veth (%q) before a rule that accepts, so a workspace could reach "+
			"the storage network or pass on another guest's storage connection; converge the host with the "+
			"collection from this release", WorkspaceStorageUnmarkedComment)
	}

	for _, p := range storage {
		if !slices.ContainsFunc(held, func(iv interval) bool { return iv.covers(p) }) {
			return fmt.Errorf("egress: the host role's guard admits no storage network covering %s, so this "+
				"workspace's storage traffic there would be dropped; converge the host with the node's "+
				"node.ceph.homes.public_network", p)
		}
	}

	return nil
}

// guardTable is what a listing of the guard's table says of it.
type guardTable struct {
	// held is its storage_v4 set's elements, and found whether it has that set.
	held  []interval
	found bool
	// hooked is each of input and forward that is a chain of type filter on its own
	// hook, and flagged the table carrying any flag: nft 1.0.9 lists dormant as the
	// table's own name in "flags", never the word (measured 2026-11-30), and the role
	// writes none.
	hooked  map[string]bool
	flagged bool
}

// guardTableStorage reads a listing of the guard's table; a listing with no
// billet_guard table in it is an error.
func guardTableStorage(doc nftDocument) (guardTable, error) {
	table := false

	g := guardTable{hooked: map[string]bool{}}

	for _, entry := range doc.Nftables {
		if raw, ok := entry["table"]; ok {
			var t struct {
				Family string          `json:"family"`
				Name   string          `json:"name"`
				Flags  json.RawMessage `json:"flags"`
			}

			if json.Unmarshal(raw, &t) == nil && t.Family == "inet" && t.Name == "billet_guard" {
				table = true
				g.flagged = g.flagged || len(t.Flags) > 0
			}
		}

		if raw, ok := entry["chain"]; ok {
			var c struct {
				Name string `json:"name"`
				Type string `json:"type"`
				Hook string `json:"hook"`
			}

			if json.Unmarshal(raw, &c) == nil && (c.Name == "input" || c.Name == "forward") &&
				c.Type == "filter" && c.Hook == c.Name {
				g.hooked[c.Name] = true
			}
		}

		raw, ok := entry["set"]
		if !ok {
			continue
		}

		var set struct {
			Name string            `json:"name"`
			Elem []json.RawMessage `json:"elem"`
		}
		if err := json.Unmarshal(raw, &set); err != nil {
			return guardTable{}, fmt.Errorf("egress: the host role's guest firewall could not be read: %w", err)
		}

		if set.Name != "storage_v4" {
			continue
		}

		g.found = true

		for _, e := range set.Elem {
			iv, err := elementInterval(e)
			if err != nil {
				return guardTable{}, fmt.Errorf("egress: the host role's storage network could not be read: %w", err)
			}

			g.held = append(g.held, iv)
		}
	}

	if !table {
		return guardTable{}, errors.New("egress: nft's listing of the host role's guest firewall holds no table " +
			"inet billet_guard, so whether it keeps a workspace off the storage network is not known")
	}

	return g, nil
}

// workspaceUnmarkedDroppedFirst answers whether rules drop unmarked storage traffic
// from every workspace's veth before any rule could let a packet on.
func workspaceUnmarkedDroppedFirst(rules []guardRule) bool {
	for _, r := range rules {
		if r.dropsWorkspaceUnmarked() {
			return true
		}

		if r.passes {
			return false
		}
	}

	return false
}

// unmarkedDroppedFirst answers whether rules drop unmarked storage traffic before
// any rule could let a packet on.
func unmarkedDroppedFirst(rules []guardRule, storage []netip.Prefix, shared []interval,
	guests []netip.Prefix,
) bool {
	for _, r := range rules {
		if r.dropsUnmarked(storage, shared, guests) {
			return true
		}

		if r.passes {
			return false
		}
	}

	return false
}

// guardMatch is one match of a rule, as nft's JSON lists it.
type guardMatch struct {
	Op   string `json:"op"`
	Left struct {
		Meta *struct {
			Key string `json:"key"`
		} `json:"meta"`
		Payload *struct {
			Protocol string `json:"protocol"`
			Field    string `json:"field"`
		} `json:"payload"`
	} `json:"left"`
	Right json.RawMessage `json:"right"`
}

// rulesIn reads the rules of a listing, in order: chain's alone when it is named, as a
// table's listing holds every chain's.
func rulesIn(doc nftDocument, chain string) ([]guardRule, error) {
	var rules []guardRule

	for _, entry := range doc.Nftables {
		raw, ok := entry["rule"]
		if !ok {
			continue
		}

		var r struct {
			Chain   string                       `json:"chain"`
			Comment string                       `json:"comment"`
			Expr    []map[string]json.RawMessage `json:"expr"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}

		if chain != "" && r.Chain != chain {
			continue
		}

		rule := guardRule{comment: r.Comment}

		for _, e := range r.Expr {
			if len(e) != 1 {
				rule.unread, rule.passes = true, true

				continue
			}

			for kind, body := range e {
				switch kind {
				case "accept":
					rule.accept, rule.passes = true, true
				case "jump", "goto", "return", "vmap", "queue":
					rule.passes = true
				case "drop", "reject":
					rule.drops = true
				case "limit":
					// A LIMIT NARROWS WHAT A RULE MATCHES (a drop over a rate, or under it), and
					// lets nothing on by itself: a limited drop is no whole drop.
					rule.unread = true
				case "counter", "log":
				case "match":
					var m guardMatch
					if err := json.Unmarshal(body, &m); err != nil {
						return nil, err
					}

					readMatch(&rule, m)
				default:
					rule.unread, rule.passes = true, true
				}
			}
		}

		rules = append(rules, rule)
	}

	return rules, nil
}

// readMatch takes one match into r.
func readMatch(r *guardRule, m guardMatch) {
	switch {
	case m.Left.Meta != nil && m.Left.Meta.Key == "mark":
		var mark uint64

		// A SECOND MATCH OF THE MARK NARROWS THE RULE, and one contradicting the first
		// (equal and unequal) matches no packet at all, so neither is a whole rule.
		ours := json.Unmarshal(m.Right, &mark) == nil && mark == uint64(StorageMark)
		r.unread = r.unread || r.markEq || r.markNe
		r.markEq = r.markEq || (ours && m.Op == "==")
		r.markNe = r.markNe || (ours && m.Op == "!=")
		r.unread = r.unread || !ours || (m.Op != "==" && m.Op != "!=")
	case m.Left.Meta != nil && m.Left.Meta.Key == "iifname":
		var set string

		known := m.Op == "==" && json.Unmarshal(m.Right, &set) == nil &&
			(set == "@guest_ifaces" || set == workspaceLinks)
		if known && r.iface == "" {
			r.iface = set
		} else {
			r.unread = true
		}
	case m.Left.Payload != nil && m.Left.Payload.Field == "daddr" && m.Op == "==":
		var set string
		if json.Unmarshal(m.Right, &set) == nil && set == "@storage_v4" {
			r.inSet = true
		} else {
			r.unread = true
		}
	case m.Left.Payload != nil && m.Left.Payload.Field == "daddr" && m.Op == "!=":
		// ONE BILLET CANNOT READ (a named set, an IPv6 one) IS AN UNREAD MATCH, which
		// only narrows a storage rule and refuses an unmarked drop: never a chain
		// that could not be read, which would refuse every home on the host.
		excluded, err := intervalsOf(m.Right)
		if err != nil || m.Left.Payload.Protocol != "ip" {
			r.unread = true

			return
		}

		r.excluded = append(r.excluded, excluded...)
	case m.Left.Payload != nil && m.Left.Payload.Protocol == "tcp" && m.Left.Payload.Field == "dport" && m.Op == "==":
		if coversStoragePorts(m.Right) {
			r.ports = true
		} else {
			r.unread = true
		}
	default:
		r.unread = true
	}
}

// coversStoragePorts answers whether a port match's right side (a port, or an
// anonymous set of ports and ranges) holds every one of StoragePorts.
func coversStoragePorts(raw json.RawMessage) bool {
	var held [][2]int

	add := func(e json.RawMessage) bool {
		var port int
		if json.Unmarshal(e, &port) == nil {
			held = append(held, [2]int{port, port})

			return true
		}

		var rng struct {
			Range []int `json:"range"`
		}
		if json.Unmarshal(e, &rng) == nil && len(rng.Range) == 2 {
			held = append(held, [2]int{rng.Range[0], rng.Range[1]})

			return true
		}

		return false
	}

	var set struct {
		Set []json.RawMessage `json:"set"`
	}
	if json.Unmarshal(raw, &set) == nil && set.Set != nil {
		for _, e := range set.Set {
			if !add(e) {
				return false
			}
		}
	} else if !add(raw) {
		return false
	}

	want, ok := storagePortRanges()
	if !ok {
		return false
	}

	for _, w := range want {
		if !slices.ContainsFunc(held, func(h [2]int) bool { return h[0] <= w[0] && w[1] <= h[1] }) {
			return false
		}
	}

	return true
}

// storagePortRanges is StoragePorts as ranges, from the one spelling of it.
func storagePortRanges() ([][2]int, bool) {
	var out [][2]int

	for _, part := range strings.Split(StoragePorts, ", ") {
		first, last, isRange := strings.Cut(part, "-")
		if !isRange {
			last = first
		}

		a, err1 := strconv.Atoi(first)
		b, err2 := strconv.Atoi(last)
		if err1 != nil || err2 != nil || a > b {
			return nil, false
		}

		out = append(out, [2]int{a, b})
	}

	return out, len(out) > 0
}

// intervalsOf reads a match's right side: one element, or an anonymous set of them.
func intervalsOf(raw json.RawMessage) ([]interval, error) {
	var set struct {
		Set []json.RawMessage `json:"set"`
	}
	if json.Unmarshal(raw, &set) == nil && set.Set != nil {
		out := make([]interval, 0, len(set.Set))

		for _, e := range set.Set {
			iv, err := elementInterval(e)
			if err != nil {
				return nil, err
			}

			out = append(out, iv)
		}

		return out, nil
	}

	iv, err := elementInterval(raw)
	if err != nil {
		return nil, err
	}

	return []interval{iv}, nil
}

// interval is one element of an IPv4 interval set, from first to last inclusive.
type interval struct{ first, last netip.Addr }

func (iv interval) covers(p netip.Prefix) bool {
	p = p.Masked()

	return iv.holds(interval{p.Addr(), lastOf(p)})
}

// overlaps answers whether iv holds any address of p.
func (iv interval) overlaps(p netip.Prefix) bool {
	o := intervalOf(p)

	return iv.first.Compare(o.last) <= 0 && o.first.Compare(iv.last) <= 0
}

// intervalOf is an IPv4 prefix's addresses.
func intervalOf(p netip.Prefix) interval {
	p = p.Masked()

	return interval{p.Addr(), lastOf(p)}
}

// holds answers whether every address of o is in iv.
func (iv interval) holds(o interval) bool {
	return iv.first.Compare(o.first) <= 0 && o.last.Compare(iv.last) <= 0
}

// lastOf is the last address of an IPv4 prefix.
func lastOf(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	n := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]) | host

	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// elementInterval reads one element as nft lists it: an address, a prefix
// ({"prefix": {"addr", "len"}}) or a range ({"range": [first, last]}), each measured
// on nftables 1.0.9. An element of another shape is could-not-tell.
func elementInterval(e json.RawMessage) (interval, error) {
	var addr string
	if json.Unmarshal(e, &addr) == nil {
		a, err := netip.ParseAddr(addr)
		if err != nil || !a.Is4() {
			return interval{}, errors.New("an element is not an IPv4 address")
		}

		return interval{a, a}, nil
	}

	var shaped struct {
		Prefix *struct {
			Addr string `json:"addr"`
			Len  int    `json:"len"`
		} `json:"prefix"`
		Range []string `json:"range"`
	}
	if err := json.Unmarshal(e, &shaped); err != nil {
		return interval{}, errors.New("an element is not one billet reads")
	}

	switch {
	case shaped.Prefix != nil:
		a, err := netip.ParseAddr(shaped.Prefix.Addr)
		if err != nil || !a.Is4() || shaped.Prefix.Len < 0 || shaped.Prefix.Len > 32 {
			return interval{}, errors.New("a prefix element is not an IPv4 prefix")
		}

		p := netip.PrefixFrom(a, shaped.Prefix.Len).Masked()

		return interval{p.Addr(), lastOf(p)}, nil
	case len(shaped.Range) == 2:
		first, err1 := netip.ParseAddr(shaped.Range[0])
		last, err2 := netip.ParseAddr(shaped.Range[1])
		if err1 != nil || err2 != nil || !first.Is4() || !last.Is4() {
			return interval{}, errors.New("a range element is not two IPv4 addresses")
		}

		return interval{first, last}, nil
	default:
		return interval{}, errors.New("an element is not one billet reads")
	}
}
