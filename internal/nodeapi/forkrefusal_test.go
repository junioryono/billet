package nodeapi

import (
	"testing"

	"github.com/junioryono/billet/internal/guestclone"
)

// A FORK'S REFUSAL IS ONE WORD OF A CLOSED SET (#1150): every reason a fork's guest refuses
// its copy for, spelled as the guest spells it, and the host's own, spelled as the
// Firecracker provider spells them (it imports no wire, so this pins its words); nothing
// else, a clone's reasons that are no fork's among it.
func TestAForkRefusalIsOneWordOfItsClosedSet(t *testing.T) {
	t.Parallel()

	for _, r := range guestclone.ForkReasons() {
		if !ForkRefusal(r).Valid() {
			t.Errorf("the fork's guest's reason %s is not one the wire carries", r)
		}
	}

	for refusal, spelled := range map[ForkRefusal]string{
		ForkGoldenPredates: "golden_predates", ForkSourcePredates: "source_predates",
		ForkNotSameOwner: "not_same_owner", ForkViewGone: "view_gone", ForkSourceUnwritten: "source_unwritten",
	} {
		if string(refusal) != spelled || !refusal.Valid() {
			t.Errorf("the host's reason %q is not spelled %q, or not one the wire carries", refusal, spelled)
		}
	}

	for _, r := range []ForkRefusal{"", "ref_not_found", "unreachable", "network", "anything a guest wrote"} {
		if r.Valid() {
			t.Errorf("%q is one the wire carries as a fork's refusal", r)
		}
	}
}
