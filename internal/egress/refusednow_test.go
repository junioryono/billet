package egress

import (
	"fmt"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// WHAT A RUNNING GUEST'S RESOLVER HAS REFUSED IS READ WITHOUT DETACHING IT (#1513), from the
// resolver its queries really reached, most asked first; after its detach, from the record
// kept for it, which is still there to be taken; and a guest attached nowhere here is
// could-not-tell, never nothing refused.
func TestAGuestsRefusedNamesAreReadWhileItRuns(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if _, _, ok := h.Refused(guestKey); ok {
		t.Fatal("a guest never attached answers what it was refused")
	}

	if err := h.Attach(t.Context(), aGuest(), listed(t, "registry-1.docker.io")); err != nil {
		t.Fatal(err)
	}

	port := h.live[guestKey].fwd.port

	for _, name := range []string{"production.cloudfront.docker.com.", "production.cloudfront.docker.com.",
		"other.example."} {
		if got := rcode(t, askUDP(t, port, aQuery(t, name, dnsmessage.TypeA))); got != dnsmessage.RCodeRefused {
			t.Fatalf("%s: rcode = %v, want refused", name, got)
		}
	}

	names, incomplete, ok := h.Refused(guestKey)
	if !ok || incomplete || len(names) != 2 ||
		names[0] != (Refused{Name: "production.cloudfront.docker.com", Count: 2}) ||
		names[1] != (Refused{Name: "other.example", Count: 1}) {
		t.Fatalf("Refused = %+v, %v, %v; want the CDN twice, then the other", names, incomplete, ok)
	}

	if _, live := h.live[guestKey]; !live {
		t.Fatal("reading what a guest was refused detached it")
	}

	h.Detach(t.Context(), guestKey)

	if again, _, ok := h.Refused(guestKey); !ok || len(again) != 2 || again[0].Name != "production.cloudfront.docker.com" {
		t.Fatalf("after its detach, Refused = %+v, %v; want the kept record's", again, ok)
	}

	rec, taken := h.Take(guestKey)
	if !taken || len(rec.Refused) != 2 {
		t.Fatalf("Take after Refused = %+v, %v; want the whole record still there", rec, taken)
	}

	if _, _, ok := h.Refused(guestKey); ok {
		t.Fatal("a guest whose record was taken answers what it was refused")
	}
}

// A GUEST THAT ASKED PAST WHAT IS KEPT IS A LOWER BOUND, read from the real host while it runs
// and after its detach; and A REGISTRY'S HOST IS KEPT PAST THE BOUND (#1513), in place of the
// least asked name that is none, since it is the one a build's declaration missed.
func TestARefusalPastTheBoundIsALowerBoundThatKeepsARegistrysHost(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "registry-1.docker.io")); err != nil {
		t.Fatal(err)
	}

	port := h.live[guestKey].fwd.port

	ask := func(name string) {
		t.Helper()

		if got := rcode(t, askUDP(t, port, aQuery(t, name, dnsmessage.TypeA))); got != dnsmessage.RCodeRefused {
			t.Fatalf("%s: rcode = %v, want refused", name, got)
		}
	}

	// EVERY KEPT NAME ASKED TWICE BUT THE LAST TWO, the least asked, of which the later in the
	// record's order is the one evicted.
	for i := range MaxRefusedNames {
		ask(fmt.Sprintf("n%02d.example.", i))

		if i < MaxRefusedNames-2 {
			ask(fmt.Sprintf("n%02d.example.", i))
		}
	}

	ask("past-the-bound.example.")
	ask("production.cloudfront.docker.com.")

	names, incomplete, ok := h.Refused(guestKey)
	if !ok || !incomplete || len(names) != MaxRefusedNames {
		t.Fatalf("Refused = %d names, incomplete %v, %v; want %d, a lower bound", len(names), incomplete, ok,
			MaxRefusedNames)
	}

	kept := map[string]bool{}
	for _, n := range names {
		kept[n.Name] = true
	}

	last := fmt.Sprintf("n%02d.example", MaxRefusedNames-1)

	switch {
	case !kept["production.cloudfront.docker.com"]:
		t.Error("a registry's host asked past the bound was not kept")
	case !kept[fmt.Sprintf("n%02d.example", MaxRefusedNames-2)]:
		t.Error("of two names asked as little, the earlier in the record's order was evicted")
	case kept[last]:
		t.Errorf("%s, the least asked, was kept in place of the registry's host", last)
	case kept["past-the-bound.example"]:
		t.Error("a name that is no registry's was kept past the bound")
	case !kept["n00.example"]:
		t.Error("a more asked name was dropped for the registry's host")
	}

	h.Detach(t.Context(), guestKey)

	after, incomplete, ok := h.Refused(guestKey)
	if !ok || !incomplete || !slices.ContainsFunc(after, func(r Refused) bool {
		return r.Name == "production.cloudfront.docker.com"
	}) {
		t.Errorf("after its detach, Refused says %d names, incomplete %v, %v; want the kept record's lower bound "+
			"with the registry's host", len(after), incomplete, ok)
	}
}
