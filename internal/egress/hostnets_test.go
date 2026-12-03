package egress

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A WORKSPACE IS ATTACHED ONLY ONCE ITS HOST'S NETWORKS ARE KNOWN (#1320): routes that cannot be
// read, or an address its refusal cannot be made from, refuse the attach rather than write rules
// that refuse less than they must.
func TestAWorkspaceIsAttachedOnlyOnceItsHostsNetworksAreKnown(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		locals, routes func() ([]netip.Prefix, error)
		want           string
	}{
		"routes unread": {
			routes: func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") },
			want:   "reaches directly",
		},
		"an address that is no IPv4 network": {
			locals: func() ([]netip.Prefix, error) {
				return []netip.Prefix{netip.MustParsePrefix("2001:db8::1/64")}, nil
			},
			want: "is not an IPv4 network",
		},
	} {
		f := newFakeNft()
		h := aHost(t, f)

		if c.locals != nil {
			h.locals = c.locals
		}

		if c.routes != nil {
			h.routes = c.routes
		}

		h.Prepare(t.Context())

		if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Attach answered %v, want refused saying %q", name, err, c.want)
		}

		if slices.ContainsFunc(f.allScripts(), func(s string) bool { return strings.Contains(s, "job_"+guestKey) }) {
			t.Errorf("%s: a workspace whose host's networks are unknown was given rules", name)
		}
	}

	// A BRIDGE GUEST NEEDS NONE OF ITS ROUTES: one this node cannot read stops no listed job.
	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Errorf("a listed bridge guest was refused for routes it does not need: %v", err)
	}
}

// AN UNCERTAIN WRITE IS NEVER TAKEN FOR WRITTEN (#1320): nft can fail after the kernel took the
// script, so a rewrite it failed leaves the workspace's rules unknown, and the next sweep writes
// them though the host's networks are back to the ones they were written for.
func TestAnUncertainWriteIsWrittenAgain(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		routes []netip.Prefix
	)

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(routes), nil
	}
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "203.0.114.0/24") {
			return errors.New("nft: exit status 1")
		}

		return nil
	}
	f.mu.Unlock()

	// THE HOST JOINS A NETWORK, AND THE REWRITE FAILS.
	mu.Lock()
	routes = []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}
	mu.Unlock()

	h.verify(t.Context())

	if got := h.live[guestKey].applied; got != "" {
		t.Fatalf("a rewrite nft failed left the rules taken for %q", got)
	}

	// AND LEAVES IT AGAIN: the rules are written though the networks are the first ones.
	mu.Lock()
	routes = nil
	mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	if len(f.allScripts()) == before {
		t.Error("a sweep after an uncertain write wrote nothing, because the networks matched the old rules")
	}
}

// RULES A FLUSH TOOK ARE PUT BACK THOUGH THE HOST'S NETWORKS CANNOT BE READ (#1320), refusing
// the networks they were written for: a failed read stops a rewrite for networks that changed,
// never the repair of rules that are gone.
func TestRulesAFlushTookArePutBackThoughTheHostsNetworksCannotBeRead(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		failed bool
	)

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		if failed {
			return nil, errors.New("netlink is busy")
		}

		return []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}, nil
	}
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	// A FLUSH: the tables read, and hold none of its rules.
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	mu.Lock()
	failed = true
	mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("rules a flush took were not put back while the host's networks could not be read")
	}

	if last := scripts[len(scripts)-1]; !slices.Contains(refusedRanges(t, last, guestKey),
		netip.MustParsePrefix("203.0.114.0/24")) {
		t.Errorf("the rules put back do not refuse the network they were written for:\n%s", last)
	}
}

// A WORKSPACE'S RECORD FOUND ON A BRIDGE'S DISPATCH IS NOT INSTALLED THERE, AND STAYS AS IT WAS
// (#1320): a deny list is a workspace's, and a bridge guest's rules carry no refusal, so the
// adoption refuses before it writes anything, the record still a workspace's.
func TestAWorkspacesRecordFoundOnABridgeIsNotInstalledThere(t *testing.T) {
	t.Parallel()

	p, err := listed(t, "example.com").WithDeny([]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")})
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), p)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	file, err := h.readFile(guestKey)
	if err != nil || file.Kind != Routed || !slices.Equal(file.Deny, []string{"203.0.113.7/32"}) {
		t.Errorf("a workspace's record found on a bridge reads as %+v (%v), want it as it was", file, err)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "add rule bridge billet_egress job_"+guestKey+" ip daddr @cidr_"+guestKey) {
			t.Errorf("a workspace's list was installed on a bridge guest's chain:\n%s", s)
		}
	}

	if !strings.Contains(strings.Join(f.allScripts(), "\n"), "add element inet billet_egress_routed guests "+
		"{ \"bw-7\" : jump job_"+guestKey+" }") {
		t.Errorf("the interface the workspace's record names was not closed:\n%s", strings.Join(f.allScripts(), "\n"))
	}
}

// SO IS ONE WITH NO DENY LIST: a limited workspace's record found on a bridge's dispatch is never
// served as a bridge guest, whose rules carry none of a workspace's refusal.
func TestALimitedWorkspacesRecordFoundOnABridgeIsNotServedThere(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if file, err := h.readFile(guestKey); err != nil || file.Kind != Routed {
		t.Errorf("a limited workspace's record found on a bridge reads as %+v (%v), want it as it was", file, err)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "ip daddr @allow_"+guestKey+" accept") && strings.Contains(s, "bridge billet_egress") {
			t.Errorf("a limited workspace was served as a bridge guest:\n%s", s)
		}
	}
}

// AN UNCERTAIN WRITE KEEPS EVERY NETWORK EITHER SET OF RULES REFUSED (#1320): nft may have taken a
// rewrite for a network the host joined, so a repair made while the networks cannot be read
// refuses that network too.
func TestAnUncertainWriteKeepsEveryNetworkEitherRefused(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		routes []netip.Prefix
		failed bool
	)

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		if failed {
			return nil, errors.New("netlink is busy")
		}

		return slices.Clone(routes), nil
	}
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "203.0.114.0/24") {
			return errors.New("nft: exit status 1")
		}

		return nil
	}
	f.mu.Unlock()

	mu.Lock()
	routes = []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}
	mu.Unlock()

	h.verify(t.Context())

	// A FLUSH, WITH THE NETWORKS UNREAD.
	f.mu.Lock()
	f.refuse = nil
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	mu.Lock()
	failed = true
	mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("rules a flush took were not put back")
	}

	if last := scripts[len(scripts)-1]; !slices.Contains(refusedRanges(t, last, guestKey),
		netip.MustParsePrefix("203.0.114.0/24")) {
		t.Errorf("a repair after an uncertain write does not refuse the network it may have written:\n%s", last)
	}
}

// A REPAIR IS WRITTEN FROM THE SWEEP'S OWN READ, never a second one that may fail and fall back to
// networks older than what the sweep saw (#1320).
func TestARepairIsWrittenFromTheSweepsOwnRead(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		reads int
		armed bool
	)

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		if !armed {
			return nil, nil
		}

		reads++
		if reads > 1 {
			return nil, errors.New("netlink is busy")
		}

		return []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}, nil
	}
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	mu.Lock()
	armed = true
	mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("rules a flush took were not put back")
	}

	if last := scripts[len(scripts)-1]; !slices.Contains(refusedRanges(t, last, guestKey),
		netip.MustParsePrefix("203.0.114.0/24")) {
		t.Errorf("a repair does not refuse the network the sweep read:\n%s", last)
	}
}

// A LISTED GUEST WHOSE RECORD'S POLICY NO LONGER READS IS CLOSED BY WHAT ITS RECORD NAMES OF IT,
// AND BOOKED (#1320): its drop needs only its key, interface and kind, and comes off once it has
// gone.
func TestAListedGuestWhosePolicyNoLongerReadsIsClosedAndBooked(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)

	// A DENY LIST COVERING ITS STORAGE NETWORK, which this billet refuses to make.
	raw := `{"schema":3,"key":"` + guestKey + `","interface":"bw-7","kind":"routed","network":"bw-7",` +
		`"listed":true,"allow":["example.com"],"storage":["10.70.1.0/24"],"mark":0,"gateway":"127.0.0.1/30",` +
		`"upstream":"127.0.0.1:5353","deny":["10.70.0.0/16"]}`
	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.readFile(guestKey); err != nil {
		t.Fatalf("the record does not read, so this tests the wrong refusal: %v", err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if !strings.Contains(strings.Join(f.allScripts(), "\n"), "add rule inet billet_egress_routed job_"+guestKey+
		" drop") {
		t.Errorf("a listed workspace whose policy no longer reads was not closed:\n%s", strings.Join(f.allScripts(), "\n"))
	}

	h.mu.Lock()
	_, booked := h.orphanMarks[guestKey]
	h.mu.Unlock()

	if !booked {
		t.Error("the drop is on nobody's books, so nothing takes it off once the guest has gone")
	}
}

// A LISTED WORKSPACE A PROCESS CANNOT SERVE IS CLOSED WHOLE, AND SO IS ONE WHOSE RECORD IS GONE
// (#1320): its rules refuse the host's networks as they were, which no process would follow, and
// one with no record may be a public one.
func TestAWorkspaceAProcessCannotServeIsClosedWhole(t *testing.T) {
	t.Parallel()

	found := `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	jobs := `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`
	drop := "add rule inet billet_egress_routed job_" + guestKey + " drop"

	t.Run("limited, unserved", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.routedGuests, f.jobs = found, jobs

		h := aHost(t, f)
		keepFile(t, h, aWorkspace(), listed(t, "example.com"))
		h.locals = func() ([]netip.Prefix, error) { return nil, errors.New("no addresses") }
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if !strings.Contains(strings.Join(f.allScripts(), "\n"), drop) {
			t.Errorf("a limited workspace no process could serve was not closed whole:\n%s",
				strings.Join(f.allScripts(), "\n"))
		}
	})

	t.Run("no record", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.routedGuests, f.jobs, f.denyHeld = found, jobs, true

		h := aHost(t, f)
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if !strings.Contains(strings.Join(f.allScripts(), "\n"), drop) {
			t.Errorf("a workspace whose record is gone was not closed whole:\n%s", strings.Join(f.allScripts(), "\n"))
		}
	})
}

// A LISTED GUEST WHOSE RULES ARE GONE AND CANNOT BE PUT BACK IS CLOSED, NEVER LEFT OPEN (#1320):
// its drop needs nothing that failed.
func TestAListedGuestWhoseRulesCannotBePutBackIsClosed(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), listed(t, "example.com"))
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if !strings.Contains(strings.Join(f.allScripts(), "\n"), "add rule inet billet_egress_routed job_"+guestKey+
		" drop") {
		t.Errorf("a listed workspace whose rules could not be put back was not closed:\n%s",
			strings.Join(f.allScripts(), "\n"))
	}
}

// A DENY LIST NAMES EACH NETWORK ONCE AND NEVER COVERS A WORKSPACE'S STORAGE NETWORK (#1320),
// which is reached before any refusal: either order of the two is refused, naming both.
func TestADenyListNeverCoversAStorageNetwork(t *testing.T) {
	t.Parallel()

	deny := []netip.Prefix{netip.MustParsePrefix("10.70.0.0/16")}
	storage := []netip.Prefix{netip.MustParsePrefix("10.70.1.0/24")}

	if _, err := listed(t).WithDeny([]netip.Prefix{deny[0], deny[0]}); err == nil ||
		!strings.Contains(err.Error(), "names 10.70.0.0/16 twice") {
		t.Errorf("a deny list naming a network twice answered %v", err)
	}

	denied, err := listed(t).WithDeny(deny)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := denied.WithStorage(storage); err == nil || !strings.Contains(err.Error(),
		"the deny list's 10.70.0.0/16 covers 10.70.1.0/24") {
		t.Errorf("a storage network a deny list covers answered %v", err)
	}

	stored, err := listed(t).WithStorage(storage)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := stored.WithDeny(deny); err == nil || !strings.Contains(err.Error(),
		"the deny list's 10.70.0.0/16 covers 10.70.1.0/24") {
		t.Errorf("a deny list covering a storage network answered %v", err)
	}

	if _, err := stored.WithDeny([]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")}); err != nil {
		t.Errorf("a deny list apart from the storage network was refused: %v", err)
	}
}

// THE NODE APPLIES THE DENY LIST THE CONFIGURATION ADMITS, to the entry: a list it loads is never
// one a node refuses.
func TestTheNodesDenyBoundIsTheConfigurations(t *testing.T) {
	t.Parallel()

	if MaxDeny != config.MaxEgressDeny {
		t.Errorf("egress.MaxDeny is %d and config.MaxEgressDeny %d", MaxDeny, config.MaxEgressDeny)
	}
}

// A REWRITE WHOSE REFUSAL CANNOT BE MADE WRITES NOTHING (#1320): rules made without it would
// refuse less than the ones in force, the deny list among what they drop.
func TestARewriteWhoseRefusalCannotBeMadeWritesNothing(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		bad bool
	)

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		if bad {
			return []netip.Prefix{netip.MustParsePrefix("2001:db8::1/64")}, nil
		}

		return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil
	}
	h.Prepare(t.Context())

	p, err := listed(t, "example.com").WithDeny([]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), p); err != nil {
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
	bad = true
	mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	for _, s := range f.allScripts()[before:] {
		if strings.Contains(s, "job_"+guestKey) {
			t.Errorf("a rewrite whose refusal could not be made changed the workspace's rules:\n%s", s)
		}
	}
}

// A WORKSPACE WHOSE RECORD CANNOT BE READ AND WHOSE DENY CHAIN IS GONE IS CLOSED WHOLE (#1320):
// nothing says it was not a public one.
func TestAWorkspaceWhoseRecordCannotBeReadIsClosedWhole(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	h := aHost(t, f)
	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if !strings.Contains(strings.Join(f.allScripts(), "\n"), "add rule inet billet_egress_routed job_"+guestKey+
		" drop") {
		t.Errorf("a workspace whose record cannot be read was not closed whole:\n%s", strings.Join(f.allScripts(), "\n"))
	}
}
