package egress

import (
	"errors"
	"log/slog"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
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
