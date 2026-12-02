package egress

import (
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
	var foreign []ForeignRule

	for _, kind := range []Kind{BridgePort, Routed} {
		family, name, _ := strings.Cut(kind.table(), " ")

		out, err := run(ctx, "", "-j", "list", "map", family, name, "guests")
		if absent(err) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("egress: read the guests of %s: %w", kind.table(), err)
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

			key := strings.TrimPrefix(e.target, "job_")
			if !keyRe.MatchString(key) {
				return nil, fmt.Errorf("egress: %q in nft's map does not name a guest", e.target)
			}

			_, err := readRecord(stateDir, key)

			switch {
			case err == nil:
			case errors.Is(err, fs.ErrNotExist):
				foreign = append(foreign, ForeignRule{Key: key, Interface: iface})
			default:
				return nil, fmt.Errorf("egress: read the record of %s: %w", key, err)
			}
		}
	}

	slices.SortFunc(foreign, func(a, b ForeignRule) int { return strings.Compare(a.Interface, b.Interface) })

	return foreign, nil
}
