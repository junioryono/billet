package egress

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// heldOwn is a node's own addresses holding addrs, learned without a probe, whose record a test
// never reads.
func heldOwn(t *testing.T, addrs ...string) *OwnAddresses {
	t.Helper()

	o := NewOwnAddresses(filepath.Join(t.TempDir(), "own.json"), "https://probe.invalid/", slog.New(slog.DiscardHandler))
	o.loaded = true
	o.hold(addrs...)

	return o
}

// hold replaces what o holds with addrs, newest first.
func (o *OwnAddresses) hold(addrs ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.seen = nil
	for i, raw := range addrs {
		o.seen = append(o.seen, seenAddress{addr: netip.MustParseAddr(raw), last: time.Now().Add(-time.Duration(i) * time.Minute)})
	}
}

// refusedNets is the networks a workspace's rules in script refuse before its list is read: the
// rule that refuses the internal ranges.
func refusedNets(t *testing.T, script, key string) []string {
	t.Helper()

	for line := range strings.SplitSeq(script, "\n") {
		if nets, ok := strings.CutPrefix(strings.TrimSpace(line), "add rule inet billet_egress_routed job_"+key+" ip daddr { "); ok {
			body, tail, cut := strings.Cut(nets, " }")
			if refused := strings.Split(body, ", "); cut && strings.Contains(tail, "goto deny_"+key) &&
				slices.Contains(refused, "10.0.0.0/8") {
				return refused
			}
		}
	}

	t.Fatalf("the script refuses nothing before %s's list:\n%s", key, script)

	return nil
}

// A WORKSPACE IS REFUSED ITS NODE'S OWN ADDRESS (#1437), whatever its level, beside the host's
// networks, and so are the host's rules around every workspace.
func TestAWorkspaceIsRefusedItsNodesOwnAddress(t *testing.T) {
	t.Parallel()

	for _, level := range []string{"limited", "full"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
			h.own = heldOwn(t, "203.0.113.7")
			h.Prepare(t.Context())

			p := Public()
			if level == "limited" {
				var err error
				if p, err = Compile([]string{"example.com"}); err != nil {
					t.Fatal(err)
				}
			}

			if err := h.Attach(t.Context(), aWorkspace(), p); err != nil {
				t.Fatal(err)
			}

			refused := refusedNets(t, scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey), guestKey)
			if !slices.Contains(refused, "203.0.113.7/32") || !slices.Contains(refused, "45.12.7.128/26") {
				t.Errorf("a %s workspace is refused %v, want its node's own address and its network among them",
					level, refused)
			}

			onLink, err := h.OnLink()
			if err != nil || !slices.Contains(onLink, netip.MustParsePrefix("203.0.113.7/32")) {
				t.Errorf("the host's rules around workspaces refuse %v (%v), want its own address among them", onLink, err)
			}
		})
	}
}

// A CHANGED OWN ADDRESS IS REFUSED AT THE NEXT SWEEP (#1437), to a running workspace, the old one
// with it; and a sweep that learns nothing new writes nothing.
func TestARunningWorkspaceIsRefusedAChangedOwnAddressAtTheNextSweep(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.mu.Unlock()

	before := len(f.allScripts())

	h.verify(t.Context())

	if n := len(f.allScripts()); n != before {
		t.Fatalf("a sweep with the own address unchanged wrote %d scripts", n-before)
	}

	h.own.hold("198.51.100.20", "203.0.113.7")
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("a sweep after the own address changed wrote nothing")
	}

	if refused := refusedNets(t, scripts[len(scripts)-1], guestKey); !slices.Contains(refused, "198.51.100.20/32") ||
		!slices.Contains(refused, "203.0.113.7/32") {
		t.Errorf("after the own address changed a running workspace is refused %v, want both", refused)
	}
}

// A NODE THAT LEARNS ITS OWN ADDRESS AND HAS LEARNED NONE STARTS NO FULL WORKSPACE (#1437), and
// starts a limited one; once it learns one, a full one starts. A node that learns none starts
// either.
func TestAFullWorkspaceWaitsForItsNodesOwnAddress(t *testing.T) {
	t.Parallel()

	limited, err := Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t)
	h.Prepare(t.Context())

	if learns, refuses := h.OwnAddress(); !learns || refuses {
		t.Fatalf("a node that learns and has learned nothing says learns %v, refuses %v", learns, refuses)
	}

	if err := h.Attach(t.Context(), aWorkspace(), Public()); !errors.Is(err, ErrOwnAddressUnlearned) {
		t.Fatalf("a full workspace on a node with no own address learned attached: %v", err)
	}

	if scriptWith := len(f.allScripts()); slices.ContainsFunc(f.allScripts()[:scriptWith], func(s string) bool {
		return strings.Contains(s, "add chain inet billet_egress_routed job_"+guestKey)
	}) {
		t.Fatal("a refused full workspace's rules were written")
	}

	if err := h.Attach(t.Context(), aWorkspace(), limited); err != nil {
		t.Fatalf("a limited workspace on a node with no own address learned: %v", err)
	}

	h.Detach(t.Context(), guestKey)

	h.own.hold("203.0.113.7")

	if learns, refuses := h.OwnAddress(); !learns || !refuses {
		t.Fatalf("a node that learned an address says learns %v, refuses %v", learns, refuses)
	}

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatalf("a full workspace once the own address is learned: %v", err)
	}

	none := aHost(t, newFakeNft())
	none.locals = h.locals
	none.Prepare(t.Context())

	if learns, refuses := none.OwnAddress(); learns || refuses {
		t.Fatalf("a node that learns none says learns %v, refuses %v", learns, refuses)
	}

	if err := none.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatalf("a full workspace on a node that learns no own address: %v", err)
	}
}

// A RECONCILE ASKS THE PROBE, and what it answers is refused at that sweep (#1437).
func TestAReconcileAsksTheProbe(t *testing.T) {
	t.Parallel()

	p := newProbeServer(t, says("203.0.113.7"))

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = ownAt(t, filepath.Join(t.TempDir(), "own.json"), p, slog.New(slog.DiscardHandler))
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{})

	if p.count() != 1 {
		t.Fatalf("a reconcile asked the probe %d times, want once", p.count())
	}

	if learns, refuses := h.OwnAddress(); !learns || !refuses {
		t.Fatalf("after a reconcile the node says learns %v, refuses %v", learns, refuses)
	}

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	if refused := refusedNets(t, scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey), guestKey); !slices.Contains(refused, "203.0.113.7/32") {
		t.Errorf("a workspace attached after the reconcile is refused %v, want the address it learned", refused)
	}
}

// A FULL WORKSPACE'S LIST LEAVES ITS NODE'S OWN ADDRESS OUT (#1437), a globally routable one, and
// keeps the addresses beside it: the refusal before the list is not all that holds it.
func TestAFullWorkspacesListLeavesOutItsNodesOwnAddress(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t)
	h.own.hold("45.12.9.7")
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	cidr := cidrElements(t, scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey), guestKey)
	if covered(cidr, "45.12.9.7") || !covered(cidr, "45.12.9.6") || !covered(cidr, "45.12.9.8") {
		t.Errorf("a full workspace's list is %v, want every public address but its node's own", cidr)
	}
}

// A BROWSER SESSION'S OPEN EGRESS WAITS FOR ITS NODE'S OWN ADDRESS (#1437), as a full workspace
// does: an unlisted routed guest reaches every public address. A guest already running is
// restored from its record whatever is learned, since refusing it would close nothing it holds.
func TestAnOpenRoutedGuestWaitsForItsNodesOwnAddressAndARestoreDoesNot(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t)
	h.own.timeout = 50 * time.Millisecond
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); !errors.Is(err, ErrOwnAddressUnlearned) {
		t.Fatalf("an open routed guest on a node with no own address learned answered %v", err)
	}

	h.own.hold("203.0.113.7")

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatalf("an open routed guest once the own address is learned: %v", err)
	}

	// A RUNNING FULL WORKSPACE'S RECORD, its rules gone, on a node that has learned nothing: put back.
	f2 := newFakeNft()
	h2 := aHost(t, f2)
	h2.locals = h.locals
	h2.own = heldOwn(t)
	h2.own.timeout = 50 * time.Millisecond
	keepFile(t, h2, aWorkspace(), Public())
	h2.Prepare(t.Context())
	h2.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if g := h2.live[guestKey]; g == nil || g.lost || !g.policy.IsPublic() {
		t.Fatalf("a running full workspace was not restored on a node that has learned no own address: %+v", g)
	}

	scriptWith(t, f2, "add chain inet billet_egress_routed job_"+guestKey)
}

// PAST THE BOUND NO ADDRESS IS GIVEN UP FOR A NEW ANSWER (#1437): a probe that answers new
// addresses can never push the real one out, and while an answer does not fit the node cannot
// tell, so it starts no full workspace; an answer it holds makes it sure again.
func TestANewAnswerPastTheBoundGivesNothingUp(t *testing.T) {
	t.Parallel()

	p := newProbeServer(t, says("203.0.113.200"))

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = ownAt(t, filepath.Join(t.TempDir(), "own.json"), p, slog.New(slog.DiscardHandler))
	h.Prepare(t.Context())

	var held []string
	for i := range MaxOwnAddresses {
		held = append(held, netip.AddrFrom4([4]byte{203, 0, 113, byte(10 + i)}).String())
	}

	h.own.loaded = true
	h.own.hold(held...)

	if learns, refuses := h.OwnAddress(); !learns || !refuses {
		t.Fatalf("a node holding %d says learns %v, refuses %v", MaxOwnAddresses, learns, refuses)
	}

	h.own.Learn(t.Context())

	got := h.own.Held()
	if len(got) != MaxOwnAddresses || slices.Contains(got, netip.MustParseAddr("203.0.113.200")) ||
		!slices.Contains(got, netip.MustParseAddr("203.0.113.10")) {
		t.Fatalf("after a new answer past the bound it holds %v, want the %d it held", got, MaxOwnAddresses)
	}

	if _, refuses := h.OwnAddress(); refuses {
		t.Fatal("a node whose newest answer it could not hold says it refuses its own address")
	}

	if err := h.Attach(t.Context(), aWorkspace(), Public()); !errors.Is(err, ErrOwnAddressUnlearned) {
		t.Fatalf("a full workspace on a node whose answer did not fit answered %v", err)
	}

	p.answer(says("203.0.113.12"))
	h.own.Learn(t.Context())

	if _, refuses := h.OwnAddress(); !refuses {
		t.Fatal("a node answered an address it holds does not say it refuses its own address again")
	}
}

// A SWEEP THAT LEARNS AN ADDRESS AND CANNOT READ THE HOST'S ROUTES CLOSES A WORKSPACE ITS RULES DO
// NOT REFUSE (#1437): the address is known, and what the rules were written from is not enough;
// one whose rules already refuse every address held is left as it is.
func TestAWorkspaceIsClosedWhenItsOwnAddressIsLearnedAndTheRoutesCannotBeRead(t *testing.T) {
	t.Parallel()

	drop := "add rule inet billet_egress_routed job_" + guestKey + " drop"

	for name, learned := range map[string][]string{
		"a new address": {"198.51.100.20", "203.0.113.7"},
		"the same one":  {"203.0.113.7"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu     sync.Mutex
				failed bool
			)

			f := newFakeNft()
			h := aHost(t, f)
			h.locals = func() ([]netip.Prefix, error) {
				return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil
			}
			h.routes = func() ([]netip.Prefix, error) {
				mu.Lock()
				defer mu.Unlock()

				if failed {
					return nil, errors.New("netlink is busy")
				}

				return nil, nil
			}
			h.own = heldOwn(t, "203.0.113.7")
			h.Prepare(t.Context())

			if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
				t.Fatal(err)
			}

			local, err := h.networks()
			if err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			f.tableListing = workspaceListing(h.live[guestKey].binding(local))
			f.mu.Unlock()

			mu.Lock()
			failed = true
			mu.Unlock()

			h.own.hold(learned...)

			before := len(f.allScripts())
			h.verify(t.Context())

			closed := slices.ContainsFunc(f.allScripts()[before:], func(s string) bool { return strings.Contains(s, drop) })
			if want := len(learned) > 1; closed != want {
				t.Errorf("closed %t, want %t", closed, want)
			}
		})
	}
}

// AN NFT ERROR NAMES NO OWN ADDRESS (#1437): nft quotes a line of a script it refuses, and a
// workspace's rules name the address, which must reach no log or command result; what the error
// wrapped is still what it is.
func TestAnNftErrorNamesNoOwnAddress(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "job_"+guestKey) {
			return fmt.Errorf("nft -f -: %w: Error: Could not process rule: 203.0.113.7/32 and 198.51.100.20",
				context.DeadlineExceeded)
		}

		return nil
	}

	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t, "203.0.113.7", "198.51.100.20")
	h.Prepare(t.Context())

	err := h.Attach(t.Context(), aWorkspace(), Public())
	if err == nil {
		t.Fatal("an attach whose rules nft refused answered nothing")
	}

	if strings.Contains(err.Error(), "203.0.113.7") || strings.Contains(err.Error(), "198.51.100.20") {
		t.Fatalf("the error names an own address: %v", err)
	}

	if !strings.Contains(err.Error(), ownAddressWords) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the error is %v, want the address written as %q and what it wrapped kept", err, ownAddressWords)
	}

	if got := h.ScrubOwnAddress(errors.New("nothing of it")); got.Error() != "nothing of it" {
		t.Errorf("an error naming no own address was changed: %v", got)
	}
}

// NFT'S ERROR IS ITS ERROR LINES ALONE, never the script line it quotes nor the marks under it: a
// public guest's list names what it leaves out by the hole, which no word scrubs (#1437).
func TestNftsErrorIsItsErrorLinesAlone(t *testing.T) {
	t.Parallel()

	stderr := "/dev/stdin:12:1-80: Error: Could not process rule: No such file or directory\n" +
		"add element inet billet_egress_routed cidr_x { 45.12.9.0/30, 45.12.9.4/32, 45.12.9.6/31 }\n" +
		"^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^\n"

	got := errorLines(stderr)
	if strings.Contains(got, "45.12.9") || strings.Contains(got, "^") ||
		!strings.Contains(got, "Error: Could not process rule: No such file or directory") {
		t.Fatalf("errorLines = %q", got)
	}

	if got := errorLines("nft: error while loading shared libraries: libnftables.so.1"); !strings.Contains(got,
		"error while loading shared libraries") {
		t.Errorf("a loader's error was dropped: %q", got)
	}

	if got := errorLines("add rule x 45.12.9.7\n"); got != "(nft named no error)" {
		t.Errorf("output naming no error read as %q", got)
	}
}
