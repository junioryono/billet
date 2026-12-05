package node

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/nodeapi"
)

// EVERY REASON A GUEST'S BUILD FAILS FOR REACHES THE WIRE AS ITS OWN (#518): through the
// node's own mapping, each to a distinct unfit reason the wire accepts, and the mapping
// names no build reason the guest never records. The spellings differ (the hold's
// timed-out, the wire's timed_out), so the test goes through the map, never the strings.
func TestEveryReasonAGuestsBuildFailsForReachesTheWire(t *testing.T) {
	t.Parallel()

	guest := guestgolden.FailedReasons()
	slices.Sort(guest)

	mapped := make([]string, 0, len(holdReasons))
	for r := range holdReasons {
		mapped = append(mapped, r)
	}

	slices.Sort(mapped)

	if !slices.Equal(guest, mapped) {
		t.Fatalf("the guest records %q and the node maps %q: each must be the other", guest, mapped)
	}

	seen := map[string]string{}

	for _, r := range guest {
		wire := holdReasons[r]

		if err := (nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: wire}).Check(); err != nil {
			t.Errorf("the guest's %q reaches the wire as %q, which the wire refuses: %v", r, wire, err)
		}

		if other, ok := seen[wire]; ok {
			t.Errorf("the guest's %q and %q both reach the wire as %q", r, other, wire)
		}

		seen[wire] = r
	}
}
