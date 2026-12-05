package egress

import (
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
