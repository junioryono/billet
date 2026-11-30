package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
)

// checkStorageGuard answers whether the host role's guard admits this guest's
// storage network: in both chains a guest's storage packets cross (forward, to a
// daemon on another host, and input, to one on this host), a rule commented
// StorageRuleComment that matches StorageMark, and a storage_v4 set that covers every
// prefix of the network. A guest given a storage network on a host whose guard does
// not would be launched to have its mounts dropped, so it is refused, and
// could-not-tell refuses too.
//
// THE SET IS ASKED, NOT ONLY THE COMMENT: a guard converged with an older
// public_network carries the rule and admits somewhere else.
func checkStorageGuard(ctx context.Context, run runFunc, storage []netip.Prefix) error {
	for _, chain := range []string{"input", "forward"} {
		out, err := run(ctx, "", "-j", "list", "chain", "inet", "billet_guard", chain)
		if err != nil {
			return fmt.Errorf("egress: could not read the host role's guest firewall chain %s, so whether it "+
				"admits a guest's storage network is not known: %w", chain, err)
		}

		ok, err := admitsStorageMark(out)
		if err != nil {
			return fmt.Errorf("egress: the host role's guest firewall chain %s could not be read: %w", chain, err)
		}

		if !ok {
			return fmt.Errorf("egress: the host role's guest firewall chain %s has no rule %q matching the "+
				"storage mark, so a guest's storage traffic would be dropped; set node.ceph.homes.public_network "+
				"in billet_config and converge the host with the collection from this release", chain,
				StorageRuleComment)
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

// admitsStorageMark answers whether a chain's listing holds a rule commented
// StorageRuleComment that matches the mark equal to StorageMark.
func admitsStorageMark(out []byte) (bool, error) {
	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		return false, err
	}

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
					} `json:"left"`
					Right json.RawMessage `json:"right"`
				} `json:"match"`
				Accept json.RawMessage `json:"accept"`
			} `json:"expr"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return false, err
		}

		if r.Comment != StorageRuleComment {
			continue
		}

		// THE WHOLE RULE: the mark, the set, never a guest network, and an accept; a
		// rule with the comment and less admits something else, or nothing.
		var marked, inSet, excludes, accepts bool

		for _, e := range r.Expr {
			if e.Accept != nil {
				accepts = true
			}

			m := e.Match
			if m == nil {
				continue
			}

			switch {
			case m.Op == "==" && m.Left.Meta != nil && m.Left.Meta.Key == "mark":
				var mark uint64
				marked = marked || (json.Unmarshal(m.Right, &mark) == nil && mark == uint64(StorageMark))
			case m.Op == "==" && m.Left.Payload != nil && m.Left.Payload.Field == "daddr":
				var set string
				inSet = inSet || (json.Unmarshal(m.Right, &set) == nil && set == "@storage_v4")
			case m.Op == "!=" && m.Left.Payload != nil && m.Left.Payload.Field == "daddr":
				excludes = true
			}
		}

		if marked && inSet && excludes && accepts {
			return true, nil
		}
	}

	return false, nil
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

// setIntervals reads a set's elements as nft lists them: an address, a prefix
// ({"prefix": {"addr", "len"}}) or a range ({"range": [first, last]}), each measured
// on nftables 1.0.9. An element of another shape is could-not-tell.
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
		var addr string
		if json.Unmarshal(e, &addr) == nil {
			a, err := netip.ParseAddr(addr)
			if err != nil {
				return nil, errors.New("an element is not an address")
			}

			held = append(held, interval{a, a})

			continue
		}

		var shaped struct {
			Prefix *struct {
				Addr string `json:"addr"`
				Len  int    `json:"len"`
			} `json:"prefix"`
			Range []string `json:"range"`
		}
		if err := json.Unmarshal(e, &shaped); err != nil {
			return nil, errors.New("an element is not one billet reads")
		}

		switch {
		case shaped.Prefix != nil:
			a, err := netip.ParseAddr(shaped.Prefix.Addr)
			if err != nil || !a.Is4() || shaped.Prefix.Len < 0 || shaped.Prefix.Len > 32 {
				return nil, errors.New("a prefix element is not an IPv4 prefix")
			}

			p := netip.PrefixFrom(a, shaped.Prefix.Len).Masked()
			held = append(held, interval{p.Addr(), lastOf(p)})
		case len(shaped.Range) == 2:
			first, err1 := netip.ParseAddr(shaped.Range[0])
			last, err2 := netip.ParseAddr(shaped.Range[1])
			if err1 != nil || err2 != nil {
				return nil, errors.New("a range element is not two addresses")
			}

			held = append(held, interval{first, last})
		default:
			return nil, errors.New("an element is not one billet reads")
		}
	}

	return held, nil
}
