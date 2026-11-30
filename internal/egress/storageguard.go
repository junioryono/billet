package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
)

// StorageUnmarkedComment names the guard's rule that drops a guest's unmarked
// packets to the storage network ahead of the accept of established flows.
const StorageUnmarkedComment = "billet guest storage unmarked"

// checkStorageGuard answers whether the host role's guard admits this guest's
// storage network and nothing it must not. In both chains a guest's storage packets
// cross (forward, to a daemon on another host, and input, to one on this host): the
// whole storage rule, the mark, @storage_v4, an exclusion covering guestNet and an
// accept. In forward: the drop of unmarked storage traffic ahead of every accept of
// established flows. And a storage_v4 set covering every prefix of the network. A
// guard short of any of them would drop the guest's mounts, let it reach another
// guest, or pass it on another guest's storage connection, so it is refused, and
// could-not-tell refuses too.
//
// THE RULES ARE READ, NOT ONLY THEIR COMMENTS: a guard converged with an older
// collection carries the comment and lacks what a newer one added.
func checkStorageGuard(ctx context.Context, run runFunc, storage []netip.Prefix, guestNet netip.Prefix) error {
	for _, chain := range []string{"input", "forward"} {
		out, err := run(ctx, "", "-j", "list", "chain", "inet", "billet_guard", chain)
		if err != nil {
			return fmt.Errorf("egress: could not read the host role's guest firewall chain %s, so whether it "+
				"admits a guest's storage network is not known: %w", chain, err)
		}

		rules, err := guardRules(out)
		if err != nil {
			return fmt.Errorf("egress: the host role's guest firewall chain %s could not be read: %w", chain, err)
		}

		if !slices.ContainsFunc(rules, func(r guardRule) bool { return r.admitsStorage(guestNet) }) {
			return fmt.Errorf("egress: the host role's guest firewall chain %s has no rule %q that admits the "+
				"storage mark to the storage network and not to %s, so a guest's storage traffic would be dropped "+
				"or reach another guest; set node.ceph.homes.public_network in billet_config and converge the "+
				"host with the collection from this release", chain, StorageRuleComment, guestNet)
		}

		if chain == "forward" && !unmarkedDroppedFirst(rules) {
			return fmt.Errorf("egress: the host role's guest firewall chain forward does not drop unmarked "+
				"storage traffic (%q) before it accepts established flows, so a guest could pass on another "+
				"guest's storage connection; converge the host with the collection from this release",
				StorageUnmarkedComment)
		}
	}

	out, err := run(ctx, "", "-j", "list", "set", "inet", "billet_guard", "storage_v4")
	if err != nil {
		return fmt.Errorf("egress: could not read the host role's storage network (set storage_v4 in table "+
			"inet billet_guard), so whether it admits this guest's is not known: %w", err)
	}

	held, err := setIntervals(out)
	if err != nil {
		return fmt.Errorf("egress: the host role's storage network could not be read: %w", err)
	}

	for _, p := range storage {
		if !slices.ContainsFunc(held, func(iv interval) bool { return iv.covers(p) }) {
			return fmt.Errorf("egress: the host role's guard admits no storage network covering %s, so this "+
				"guest's storage traffic there would be dropped; converge the host with the node's "+
				"node.ceph.homes.public_network", p)
		}
	}

	return nil
}

// guardRule is one rule of a guard chain, as far as the storage checks read it.
type guardRule struct {
	comment string
	// markEq and markNe are a match of the mark equal, and unequal, to StorageMark.
	markEq, markNe bool
	// inSet is a match of the destination in @storage_v4.
	inSet bool
	// excluded is what a match of the destination unequal to excludes.
	excluded []interval
	// established is a match of the connection's state that names established.
	established   bool
	accept, drops bool
}

// admitsStorage answers whether r is the whole storage rule, its exclusion covering
// guestNet.
func (r guardRule) admitsStorage(guestNet netip.Prefix) bool {
	return r.comment == StorageRuleComment && r.markEq && r.inSet && r.accept &&
		slices.ContainsFunc(r.excluded, func(iv interval) bool { return iv.covers(guestNet) })
}

// unmarkedDroppedFirst answers whether rules drop unmarked storage traffic before
// any rule accepts established flows.
func unmarkedDroppedFirst(rules []guardRule) bool {
	for _, r := range rules {
		if r.comment == StorageUnmarkedComment && r.markNe && r.inSet && r.drops {
			return true
		}

		if r.established && r.accept {
			return false
		}
	}

	return false
}

// guardRules reads a chain's listing into its rules, in order.
func guardRules(out []byte) ([]guardRule, error) {
	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, err
	}

	var rules []guardRule

	for _, entry := range doc.Nftables {
		raw, ok := entry["rule"]
		if !ok {
			continue
		}

		var r struct {
			Comment string `json:"comment"`
			Expr    []struct {
				Match *struct {
					Op   string `json:"op"`
					Left struct {
						Meta *struct {
							Key string `json:"key"`
						} `json:"meta"`
						Payload *struct {
							Field string `json:"field"`
						} `json:"payload"`
						CT *struct {
							Key string `json:"key"`
						} `json:"ct"`
					} `json:"left"`
					Right json.RawMessage `json:"right"`
				} `json:"match"`
				Accept json.RawMessage `json:"accept"`
				Drop   json.RawMessage `json:"drop"`
			} `json:"expr"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}

		rule := guardRule{comment: r.Comment}

		for _, e := range r.Expr {
			rule.accept = rule.accept || e.Accept != nil
			rule.drops = rule.drops || e.Drop != nil

			m := e.Match
			if m == nil {
				continue
			}

			switch {
			case m.Left.Meta != nil && m.Left.Meta.Key == "mark":
				var mark uint64
				if json.Unmarshal(m.Right, &mark) == nil && mark == uint64(StorageMark) {
					rule.markEq = rule.markEq || m.Op == "=="
					rule.markNe = rule.markNe || m.Op == "!="
				}
			case m.Left.Payload != nil && m.Left.Payload.Field == "daddr" && m.Op == "==":
				var set string
				rule.inSet = rule.inSet || (json.Unmarshal(m.Right, &set) == nil && set == "@storage_v4")
			case m.Left.Payload != nil && m.Left.Payload.Field == "daddr" && m.Op == "!=":
				excluded, err := intervalsOf(m.Right)
				if err != nil {
					return nil, err
				}

				rule.excluded = append(rule.excluded, excluded...)
			case m.Left.CT != nil && m.Left.CT.Key == "state":
				rule.established = rule.established || namesEstablished(m.Right)
			}
		}

		rules = append(rules, rule)
	}

	return rules, nil
}

// namesEstablished answers whether a ct state match's right side names
// established: one state, or a list of them.
func namesEstablished(raw json.RawMessage) bool {
	var state string
	if json.Unmarshal(raw, &state) == nil {
		return state == "established"
	}

	var states []string

	return json.Unmarshal(raw, &states) == nil && slices.Contains(states, "established")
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

	return iv.first.Compare(p.Addr()) <= 0 && lastOf(p).Compare(iv.last) <= 0
}

// lastOf is the last address of an IPv4 prefix.
func lastOf(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	n := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]) | host

	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// setIntervals reads a set's elements as nft lists them.
func setIntervals(out []byte) ([]interval, error) {
	raw, err := one(out, "set")
	if err != nil {
		return nil, err
	}

	var set struct {
		Elem []json.RawMessage `json:"elem"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, err
	}

	held := make([]interval, 0, len(set.Elem))

	for _, e := range set.Elem {
		iv, err := elementInterval(e)
		if err != nil {
			return nil, err
		}

		held = append(held, iv)
	}

	return held, nil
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
