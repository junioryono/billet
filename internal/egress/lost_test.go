package egress

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// closedFixture is the two tables nft listed after baseScript and closedScript, for k1 on tap1
// (bridge) and k2 on veth1 (routed), measured on kernel 7.0 with nft 1.0.9 on 2026-12-04.
func closedFixture(t *testing.T) map[string]json.RawMessage {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "closed-tables.json"))
	if err != nil {
		t.Fatal(err)
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}

	return doc
}

// closedListing answers a listing of table as the fixture holds it, its guest renamed to key on
// iface: what a kernel holding that guest closed lists.
func closedListing(t *testing.T, table, key, iface string) string {
	t.Helper()

	listing := string(closedFixture(t)[table])
	if listing == "" {
		return `{"nftables":[]}`
	}

	for _, r := range []struct{ from, to string }{
		{"job_k1", "job_" + key}, {"job_k2", "job_" + key}, {`"tap1"`, `"` + iface + `"`}, {`"veth1"`, `"` + iface + `"`},
	} {
		listing = strings.ReplaceAll(listing, r.from, r.to)
	}

	return listing
}

// fixtureRules is the fixture's tables, each listing passed through edit first.
func fixtureRules(t *testing.T, edit func(table string, entries []map[string]any) []map[string]any) heldRules {
	t.Helper()

	read := func(table string) ruleTable {
		var doc struct {
			Nftables []map[string]any `json:"nftables"`
		}
		if err := json.Unmarshal(closedFixture(t)[table], &doc); err != nil {
			t.Fatal(err)
		}

		entries := doc.Nftables
		if edit != nil {
			entries = edit(table, entries)
		}

		out, err := json.Marshal(map[string]any{"nftables": entries})
		if err != nil {
			t.Fatal(err)
		}

		rt, err := parseRuleTable(out)
		if err != nil {
			t.Fatal(err)
		}

		return rt
	}

	empty, err := parseRuleTable([]byte(`{"nftables":[]}`))
	if err != nil {
		t.Fatal(err)
	}

	return heldRules{bridge: read("bridge billet_egress"), routed: read("inet billet_egress_routed"), nat: empty}
}

// rulesOf reads the chain a listing's rule entry is in, or "".
func ruleChain(e map[string]any) string {
	r, ok := e["rule"].(map[string]any)
	if !ok {
		return ""
	}

	chain, _ := r["chain"].(string)

	return chain
}

// A CLOSED GUEST IS PROVED BY ITS VERDICTS, as nft lists them: its interface dispatches to its
// chain from a hooked base chain, and that chain is closedScript's and nothing else. EACH PART
// TAKEN AWAY, OR A RULE BESIDE IT, IS NOT PROVED: a chain of one rule that is not a drop (an open
// routed guest's DNS mark) is no closed guest, and a drop with an accept after it is not one.
func TestAClosedGuestIsProvedByItsVerdicts(t *testing.T) {
	t.Parallel()

	if held := fixtureRules(t, nil); !held.closes("k1", "tap1", BridgePort) || !held.closes("k2", "veth1", Routed) {
		t.Fatal("the closed tables nft listed read as not closed")
	}

	if fixtureRules(t, nil).closes("k1", "tap9", BridgePort) {
		t.Fatal("an interface nothing dispatches read as closed")
	}

	drop := func(match func(table string, e map[string]any) bool) func(string, []map[string]any) []map[string]any {
		return func(table string, entries []map[string]any) []map[string]any {
			return slices.DeleteFunc(slices.Clone(entries), func(e map[string]any) bool { return match(table, e) })
		}
	}

	replaceRule := func(chain string, expr string) func(string, []map[string]any) []map[string]any {
		return func(_ string, entries []map[string]any) []map[string]any {
			out := slices.Clone(entries)

			for i, e := range out {
				if ruleChain(e) != chain {
					continue
				}

				r := map[string]any{}
				for k, v := range e["rule"].(map[string]any) {
					r[k] = v
				}

				var x any
				if err := json.Unmarshal([]byte(expr), &x); err != nil {
					t.Fatal(err)
				}

				r["expr"] = x
				out[i] = map[string]any{"rule": r}
			}

			return out
		}
	}

	appendRule := func(chain, expr string) func(string, []map[string]any) []map[string]any {
		return func(_ string, entries []map[string]any) []map[string]any {
			var x any
			if err := json.Unmarshal([]byte(expr), &x); err != nil {
				t.Fatal(err)
			}

			return append(slices.Clone(entries), map[string]any{"rule": map[string]any{"chain": chain, "expr": x}})
		}
	}

	for _, c := range []struct {
		name string
		edit func(string, []map[string]any) []map[string]any
	}{
		{"its dispatch", drop(func(_ string, e map[string]any) bool { return e["map"] != nil })},
		{"the base chain's dispatch rule", drop(func(_ string, e map[string]any) bool { return ruleChain(e) == "prerouting" })},
		{"the base chain's hook", drop(func(_ string, e map[string]any) bool {
			c, ok := e["chain"].(map[string]any)

			return ok && c["name"] == "prerouting"
		})},
		{"the drop", drop(func(_ string, e map[string]any) bool {
			r, ok := e["rule"].(map[string]any)

			return ok && strings.HasPrefix(ruleChain(e), "job_") && strings.Contains(mustJSON(t, r["expr"]), `"drop"`)
		})},
		{"the IP layer's refusal of a port", drop(func(_ string, e map[string]any) bool { return ruleChain(e) == "port_l3" })},
		{"the port in the refused set", drop(func(_ string, e map[string]any) bool {
			s, ok := e["set"].(map[string]any)

			return ok && s["name"] == "bridge_ports"
		})},
		{"an accept after the drop", appendRule("job_k1", `[{"accept": null}]`)},
		{"a counter beside the drop", replaceRule("job_k2", `[{"counter": null}, {"drop": null}]`)},
		{"an open routed guest's DNS mark in place of the drop", replaceRule("job_k2",
			`[{"mangle": {"key": {"meta": {"key": "mark"}}, "value": 2984706049}}]`)},
	} {
		held := fixtureRules(t, c.edit)
		if held.closes("k1", "tap1", BridgePort) && held.closes("k2", "veth1", Routed) {
			t.Errorf("tables without %s read as closed", c.name)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()

	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

// failInstalls has f refuse every script that would install a guest's served rules, which
// closedScript never writes.
func failInstalls(f *fakeNft) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "redirect to :") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
}

// closedTables has f list its tables as a kernel holding key closed on iface does.
func closedTables(t *testing.T, f *fakeNft, key, iface string) {
	t.Helper()

	bridge := closedListing(t, "bridge billet_egress", key, iface)
	routed := closedListing(t, "inet billet_egress_routed", key, iface)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.tableListing = func(call string) string {
		switch {
		case strings.Contains(call, "bridge billet_egress"):
			return bridge
		case strings.Contains(call, "inet billet_egress_routed"):
			return routed
		}

		return `{"nftables":[]}`
	}
}

// closesWritten counts the scripts that wrote key's drop on iface.
func closesWritten(f *fakeNft, table, key, iface string) int {
	n := 0

	for _, s := range f.allScripts() {
		if strings.Contains(s, "add rule "+table+" job_"+key+" drop") &&
			strings.Contains(s, `add element `+table+` guests { "`+iface+`" : jump job_`+key+` }`) &&
			!strings.Contains(s, "redirect to :") {
			n++
		}
	}

	return n
}

// A LISTED CI JOB WHOSE RULES A FLUSH TOOK AND THAT CANNOT HAVE THEM BACK IS LOST: closed, booked
// before its drop is written, and its job owed its end. ITS DROP IS HELD WHILE ITS VERDICTS PROVE IT,
// written again when they do not, and once its rules can go back it is served, its end still owed.
// ITS DETACH TAKES IT OFF the ordinary way, its interface free for the next guest.
func TestAListedGuestWhoseRulesCannotGoBackIsClosedUntilTheyCan(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.writeFile(aGuest(), listed(t, "example.com"), 0xb1e70005); err != nil {
		t.Fatal(err)
	}

	failInstalls(f)
	closedTables(t, f, guestKey, guestTap)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || !a.lost || a.fwd != nil {
		t.Fatalf("a guest whose rules could not go back is not booked lost: %+v", a)
	}

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 1 {
		t.Fatalf("its drop was written %d times, want once", n)
	}

	if h.byIface[guestTap] != guestKey {
		t.Fatalf("its interface is booked to %q", h.byIface[guestTap])
	}

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v, want its job owed its end", got)
	}

	// PROVED, IT IS LEFT AS IT IS.
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 1 {
		t.Fatalf("a drop its verdicts prove was written again: %d", n)
	}

	// NOT PROVED, IT IS WRITTEN AGAIN.
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 2 {
		t.Fatalf("a drop nothing proves was not written again: %d", n)
	}

	// ITS RULES CAN GO BACK NOW: it is served, and its job is still owed its end.
	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || a.lost || a.fwd == nil || a.mark != 0xb1e70005 {
		t.Fatalf("a lost guest whose rules can go back is not served on its mark: %+v", a)
	}

	scriptWith(t, f, "add chain bridge billet_egress deny_"+guestKey)

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v after its rules went back, want its end still owed", got)
	}

	h.Detach(t.Context(), guestKey)

	if rec, ok := h.Take(guestKey); !ok || !rec.Listed || !rec.Incomplete {
		t.Fatalf("record = %+v, %v", rec, ok)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v after its detach", got)
	}

	if _, held := h.byIface[guestTap]; held {
		t.Fatal("its interface is still booked")
	}

	if err := h.Attach(t.Context(), Attachment{Key: "billet-next", Interface: guestTap, Network: "billet0",
		Kind: BridgePort, Made: true}, listed(t, "example.org")); err != nil {
		t.Fatalf("the next guest on its interface was refused: %v", err)
	}
}

// A DROP WHOSE nft FAILED IS STILL OWNED: the guest is booked lost before the drop is written, so an
// nft that may or may not have committed leaves it closed by the next sweep, and its detach takes off
// whatever it left.
func TestALostGuestWhoseDropFailedIsStillOwned(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "job_"+guestKey) && !strings.Contains(script, "delete ") {
			return errors.New("signal: killed")
		}

		return nil
	}
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest whose drop failed is not owned: %+v", a)
	}

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "redirect to :") {
			return errors.New("Operation not permitted")
		}

		return nil
	}
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n == 0 {
		t.Fatal("the next sweep did not close it")
	}

	h.Detach(t.Context(), guestKey)
	scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)
}

// RULES WITH NO RECORD OF THEIR POLICY ARE LOST, closed whole and not served; THEIR JOB IS NOT ENDED
// FOR THEM, its list's rules having been in force throughout. A record that cannot be read behind no
// deny chain is lost too, its job not ended, and once it reads its guest is served.
func TestRulesNothingCanServeAreLostWithoutEndingTheirJob(t *testing.T) {
	t.Parallel()

	t.Run("no record", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.denyHeld = true
		aFoundGuest(f, 0xb1e70009)
		closedTables(t, f, guestKey, guestTap)

		h := aHost(t, f)
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || !a.lost || !a.unproved {
			t.Fatalf("rules with no record are not lost on the inventory's word: %+v", a)
		}

		if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 1 {
			t.Fatalf("closed %d times", n)
		}

		if got := h.Ending(); len(got) != 0 {
			t.Fatalf("Ending() = %v for a list whose rules were in force", got)
		}
	})

	t.Run("an unreadable record", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		aFoundGuest(f, 0xb1e70009)
		closedTables(t, f, guestKey, guestTap)

		h := aHost(t, f)
		path := filepath.Join(h.stateDir, guestKey+recordSuffix)
		keepFile(t, h, aGuest(), listed(t, "example.com"))

		if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}

		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || !a.lost || !a.unknown {
			t.Fatalf("a guest with an unreadable record is not lost as unknown: %+v", a)
		}

		if got := h.Ending(); len(got) != 0 {
			t.Fatalf("Ending() = %v for a guest nothing says lost its rules", got)
		}

		keepFile(t, h, aGuest(), listed(t, "example.com"))
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || a.lost || a.fwd == nil {
			t.Fatalf("a lost guest whose record reads again is not served: %+v", a)
		}
	})
}

// A FOUND LIST WHOSE ADOPTION FAILS IS LOST, and its job is owed its end only when its rules had gone
// before: a deny chain still there is a list that was in force.
func TestAFailedAdoptionEndsAJobOnlyWhenItsRulesHadGone(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name     string
		denyHeld bool
		ending   bool
	}{{"rules gone", false, true}, {"rules in force", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.denyHeld = c.denyHeld
			aFoundGuest(f, 0xb1e70009)
			closedTables(t, f, guestKey, guestTap)

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())
			failInstalls(f)

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if a := h.live[guestKey]; a == nil || !a.lost {
				t.Fatalf("a list whose adoption failed is not lost: %+v", a)
			}

			if got := len(h.Ending()) == 1; got != c.ending {
				t.Fatalf("its job owed its end: %t, want %t", got, c.ending)
			}
		})
	}
}

// A SERVED CI JOB WHOSE RULES GO WHILE THE HOST'S ADDRESSES CANNOT BE READ, OR WHOSE RULES CANNOT BE
// WRITTEN AGAIN, IS CLOSED and its job owed its end: it never runs open until a later sweep.
func TestAServedListThatCannotBeRepairedIsClosedAndItsJobEnded(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		stage  func(f *fakeNft)
		locals bool
	}{
		{"addresses unread", nil, true},
		{"rules refused", failInstalls, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()

			var unreadable bool

			h := aHost(t, f)
			h.locals = func() ([]netip.Prefix, error) {
				if unreadable {
					return nil, errors.New("netlink: dump interrupted")
				}

				return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil
			}
			h.Prepare(t.Context())

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			f.tableListing = func(string) string { return `{"nftables":[]}` }
			f.mu.Unlock()

			unreadable = c.locals
			if c.stage != nil {
				c.stage(f)
			}

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 1 {
				t.Fatalf("a served list whose rules went was closed %d times", n)
			}

			if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
				t.Fatalf("Ending() = %v", got)
			}
		})
	}
}

// A LOST GUEST THAT HAS GONE HAS ITS RULES TAKEN OFF as a found guest's are, its record and its
// interface with them, so the next guest on its tap is not refused for them.
func TestALostGuestThatHasGoneLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	failInstalls(f)
	closedTables(t, f, guestKey, guestTap)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	// ONLY WHAT COMES AFTER IT WAS LOST: the failed restore before it took off what it wrote.
	before := len(f.allScripts())

	h.Reconcile(t.Context(), map[string]bool{})

	removed := false

	for _, s := range f.allScripts()[before:] {
		removed = removed || strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey)
	}

	if !removed {
		t.Fatal("the rules of a lost guest that has gone were not taken off")
	}

	if a := h.live[guestKey]; a != nil {
		t.Fatalf("a lost guest that has gone is still booked: %+v", a)
	}

	if _, held := h.byIface[guestTap]; held {
		t.Fatal("its interface is still booked")
	}

	if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("its record is still there: %v", err)
	}
}

// A WORKSPACE'S RECORD FOUND ON A BRIDGE'S DISPATCH IS CLOSED ON BOTH, its veth's dispatch in the
// routed table among them, AND ITS REMOVAL TAKES BOTH OFF.
func TestALostGuestIsClosedAndRemovedInEveryTableItIsIn(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	workspace := Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("10.236.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")}
	keepFile(t, h, workspace, listed(t, "example.com"))
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	if closesWritten(f, bridgeTable, guestKey, guestTap) == 0 || closesWritten(f, routedTable, guestKey, veth) == 0 {
		t.Fatalf("not closed on both dispatches:\n%s", strings.Join(f.allScripts(), "\n---\n"))
	}

	f.mu.Lock()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)
	scriptWith(t, f, `delete element inet billet_egress_routed guests { "`+veth+`" }`)
	scriptWith(t, f, "delete chain inet billet_egress_routed job_"+guestKey)

	for _, iface := range []string{guestTap, veth} {
		if _, held := h.byIface[iface]; held {
			t.Errorf("%s is still booked", iface)
		}
	}
}

// A LOST GUEST'S DROP IS WRITTEN AGAIN WHEN THE TABLES CANNOT BE LISTED: it needs nothing read, and
// what it has cannot be proved.
func TestALostGuestIsClosedAgainWhenNothingCanBeRead(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	failInstalls(f)
	closedTables(t, f, guestKey, guestTap)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 1 {
		t.Fatalf("closed %d times", n)
	}

	f.mu.Lock()
	f.tableListing = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestKey, guestTap); n != 2 {
		t.Fatalf("a drop the tables could not prove was written %d times, want again", n)
	}
}

// AN INTERFACE ANOTHER GUEST HOLDS IS NEVER CLOSED FOR A LOST ONE: its element would take that guest's
// dispatch, which is that guest's.
func TestALostGuestIsNeverClosedOnAnotherGuestsInterface(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	keepFile(t, h, Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("10.236.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")},
		listed(t, "example.com"))
	h.Prepare(t.Context())

	h.mu.Lock()
	h.byIface[veth] = "billet-other"
	h.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	if closesWritten(f, bridgeTable, guestKey, guestTap) == 0 {
		t.Fatal("not closed on its own dispatch")
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, `guests { "`+veth+`" : jump job_`+guestKey) {
			t.Fatalf("closed on another guest's interface:\n%s", s)
		}
	}

	if h.byIface[veth] != "billet-other" {
		t.Fatalf("another guest's interface is booked to %q", h.byIface[veth])
	}
}

// A WORKSPACE WHOSE RULES CANNOT GO BACK IS LOST, CLOSED, AND NEVER ENDED (#1450): only a CI job's end
// is owed for rules that went.
func TestALostWorkspaceIsNeverEnded(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("10.236.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")},
		listed(t, "example.com"))
	failInstalls(f)
	closedTables(t, f, guestKey, veth)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost || a.Kind != Routed {
		t.Fatalf("a workspace whose rules could not go back is not lost: %+v", a)
	}

	if closesWritten(f, routedTable, guestKey, veth) != 1 {
		t.Fatal("the workspace was not closed")
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a workspace", got)
	}
}
