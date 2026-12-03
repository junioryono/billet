package egress

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
)

// ForeignRule is a guest's rules on an interface that a node's state directory holds no
// record of: an earlier process's of another deployment, perhaps its running guest's, which
// the node refuses to take off while a device holds the name (#1197).
type ForeignRule struct {
	Key       string
	Interface string
	// Present says a device holds Interface, as the kernel's list of links said;
	// PresentErr that it could not be told. Set by ForeignRules alone.
	Present    bool
	PresentErr error
	// RecordErr says this node's record of the guest could not be read, so whether these
	// rules are its own could not be told: they are judged as another's.
	RecordErr error
}

// ForeignRules lists, changing nothing, the guests whose rules the network namespace's
// tables hold while stateDir has no file for them, and whether a device holds each one's
// interface: a node that does not own the tables takes them only once none does, and one
// that does refuses an attach on such an interface while a device holds it. An error is
// could-not-tell: a listing or a file that could not be read.
func ForeignRules(ctx context.Context, stateDir string) ([]ForeignRule, error) {
	foreign, err := foreignRules(ctx, runNft, stateDir)
	if err != nil {
		return nil, err
	}

	for i := range foreign {
		foreign[i].Present, foreign[i].PresentErr = kernelLinkPresent(foreign[i].Interface)
	}

	return foreign, nil
}

func foreignRules(ctx context.Context, run runFunc, stateDir string) ([]ForeignRule, error) {
	dispatched, err := dispatchedNames(ctx, run)
	if err != nil {
		return nil, err
	}

	var foreign []ForeignRule

	seen := map[string]bool{}

	for _, n := range dispatched {
		if seen[n.key+" "+n.iface] {
			continue
		}

		seen[n.key+" "+n.iface] = true

		// ONE RECORD THAT CANNOT BE READ MAKES ITS OWN RULE COULD-NOT-TELL, never the whole
		// list (#1297): it is judged as another's, by its device.
		_, err := readRecord(stateDir, n.key)

		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			foreign = append(foreign, ForeignRule{Key: n.key, Interface: n.iface})
		default:
			foreign = append(foreign, ForeignRule{Key: n.key, Interface: n.iface,
				RecordErr: fmt.Errorf("egress: read the record of %s: %w", n.key, err)})
		}
	}

	slices.SortFunc(foreign, func(a, b ForeignRule) int {
		return cmp.Or(strings.Compare(a.Interface, b.Interface), strings.Compare(a.Key, b.Key))
	})

	return foreign, nil
}

// dispatchedName is an interface a keyed map dispatches to a guest's chains, and whose.
type dispatchedName struct {
	key, iface string
	kind       Kind
}

// dispatchedNames is every interface the tables dispatch to a guest by name: each kind's
// guests map, and the bridge's ports map, which a flush that stopped partway can leave alone
// (#1296). A map that is not there holds nothing; one that cannot be read is an error.
func dispatchedNames(ctx context.Context, run runFunc) ([]dispatchedName, error) {
	var names []dispatchedName

	for _, m := range []struct {
		kind         Kind
		name, prefix string
	}{{BridgePort, "guests", "job_"}, {BridgePort, "ports", "fwd_"}, {Routed, "guests", "job_"}} {
		family, table, _ := strings.Cut(m.kind.table(), " ")

		out, err := run(ctx, "", "-j", "list", "map", family, table, m.name)
		if absent(err) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("could not read this node's firewall tables: %w", err)
		}

		elements, err := parseVerdictMap(out)
		if err != nil {
			return nil, err
		}

		for _, e := range elements {
			var iface string
			if err := json.Unmarshal(e.key, &iface); err != nil {
				return nil, fmt.Errorf("egress: an interface in nft's map: %w", err)
			}

			key, ok := strings.CutPrefix(e.target, m.prefix)
			if !ok || !keyRe.MatchString(key) {
				return nil, fmt.Errorf("egress: %q in nft's %s map does not name a guest", e.target, m.name)
			}

			names = append(names, dispatchedName{key: key, iface: iface, kind: m.kind})
		}
	}

	return names, nil
}
