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
		{"job_k1", "job_" + key}, {"fwd_k1", "fwd_" + key}, {"job_k2", "job_" + key}, {`"tap1"`, `"` + iface + `"`},
		{`"veth1"`, `"` + iface + `"`},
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

	chain, ok := r["chain"].(string)
	if !ok {
		return ""
	}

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

				rule, ok := e["rule"].(map[string]any)
				if !ok {
					t.Fatalf("a rule entry that is not an object: %v", e)
				}

				r := map[string]any{}
				for k, v := range rule {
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

	chainNamed := func(name string) func(string, map[string]any) bool {
		return func(_ string, e map[string]any) bool {
			c, ok := e["chain"].(map[string]any)

			return ok && c["name"] == name
		}
	}

	mapNamed := func(name string) func(string, map[string]any) bool {
		return func(_ string, e map[string]any) bool {
			m, ok := e["map"].(map[string]any)

			return ok && m["name"] == name
		}
	}

	// EACH FAMILY IS JUDGED ON ITS OWN: bridge and routed say which of k1 and k2 the edit must leave
	// unproved, and the other is held to still being proved.
	for _, c := range []struct {
		name           string
		edit           func(string, []map[string]any) []map[string]any
		bridge, routed bool
	}{
		{"its dispatch", drop(mapNamed("guests")), true, true},
		{"the base chain's dispatch rule", drop(func(_ string, e map[string]any) bool { return ruleChain(e) == "prerouting" }),
			true, true},
		{"the base chain's hook", drop(chainNamed("prerouting")), true, true},
		{"the drop", drop(func(_ string, e map[string]any) bool {
			r, ok := e["rule"].(map[string]any)

			return ok && strings.HasPrefix(ruleChain(e), "job_") && strings.Contains(mustJSON(t, r["expr"]), `"drop"`)
		}), true, true},
		{"the table's flags", func(table string, entries []map[string]any) []map[string]any {
			out := slices.Clone(entries)
			for i, e := range out {
				if tbl, ok := e["table"].(map[string]any); ok {
					flagged := map[string]any{"flags": "ifname"}
					for k, v := range tbl {
						flagged[k] = v
					}

					out[i] = map[string]any{"table": flagged}
				}
			}

			return out
		}, true, true},
		{"the IP layer's refusal of a port", drop(func(_ string, e map[string]any) bool { return ruleChain(e) == "port_l3" }),
			true, false},
		{"the IP layer's hook", drop(chainNamed("port_l3")), true, false},
		{"the port in the refused set", drop(func(_ string, e map[string]any) bool {
			s, ok := e["set"].(map[string]any)

			return ok && s["name"] == "bridge_ports"
		}), true, false},
		{"its port's cut-off", drop(mapNamed("ports")), true, false},
		{"the table's declaration", drop(func(_ string, e map[string]any) bool { return e["table"] != nil }), true, true},
		{"the forward hook's dispatch", drop(func(_ string, e map[string]any) bool { return ruleChain(e) == "forward" }),
			true, false},
		{"the forward hook", drop(chainNamed("forward")), true, false},
		{"an accept beside its cut-off", appendRule("fwd_k1", `[{"accept": null}]`), true, false},
		{"its element on another chain", func(_ string, entries []map[string]any) []map[string]any {
			out := slices.Clone(entries)
			for i, e := range out {
				m, ok := e["map"].(map[string]any)
				if !ok || m["name"] != "guests" {
					continue
				}

				retargeted := map[string]any{}
				for k, v := range m {
					retargeted[k] = v
				}

				elems, ok := m["elem"].([]any)
				if !ok || len(elems) != 1 {
					t.Fatalf("the guests map's elements: %v", m["elem"])
				}

				elem, ok := elems[0].([]any)
				if !ok || len(elem) != 2 {
					t.Fatalf("an element of the guests map: %v", elems[0])
				}

				retargeted["elem"] = []any{[]any{elem[0],
					map[string]any{"jump": map[string]any{"target": "job_other"}}}}
				out[i] = map[string]any{"map": retargeted}
			}

			return out
		}, true, true},
		{"an accept after the drop", appendRule("job_k1", `[{"accept": null}]`), true, false},
		{"a counter beside the drop", replaceRule("job_k2", `[{"counter": null}, {"drop": null}]`), false, true},
		{"an open routed guest's DNS mark in place of the drop", replaceRule("job_k2",
			`[{"mangle": {"key": {"meta": {"key": "mark"}}, "value": 2984706049}}]`), false, true},
	} {
		held := fixtureRules(t, c.edit)

		if got := held.closes("k1", "tap1", BridgePort); got == c.bridge {
			t.Errorf("tables with %s changed: the bridge guest read as closed: %t", c.name, got)
		}

		if got := held.closes("k2", "veth1", Routed); got == c.routed {
			t.Errorf("tables with %s changed: the routed guest read as closed: %t", c.name, got)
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
func closedTables(t *testing.T, f *fakeNft, iface string) {
	t.Helper()

	bridge := closedListing(t, "bridge billet_egress", guestKey, iface)
	routed := closedListing(t, "inet billet_egress_routed", guestKey, iface)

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
func closesWritten(f *fakeNft, table, iface string) int {
	const key = guestKey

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
	closedTables(t, f, guestTap)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || !a.lost || a.fwd != nil {
		t.Fatalf("a guest whose rules could not go back is not booked lost: %+v", a)
	}

	if n := closesWritten(f, bridgeTable, guestTap); n != 1 {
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

	if n := closesWritten(f, bridgeTable, guestTap); n != 1 {
		t.Fatalf("a drop its verdicts prove was written again: %d", n)
	}

	// NOT PROVED, IT IS WRITTEN AGAIN.
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestTap); n != 2 {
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

	// BOOKED BEFORE ITS DROP: what the books held when the drop reached nft.
	var bookedFirst []bool

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if !strings.Contains(script, "job_"+guestKey) || strings.Contains(script, "delete ") {
			return nil
		}

		if !strings.Contains(script, "redirect to :") {
			h.mu.Lock()
			a := h.live[guestKey]
			bookedFirst = append(bookedFirst, a != nil && a.lost && slices.Contains(a.closeOn,
				closeTarget{guestTap, BridgePort}))
			h.mu.Unlock()
		}

		return errors.New("signal: killed")
	}
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest whose drop failed is not owned: %+v", a)
	}

	f.mu.Lock()
	seen := slices.Clone(bookedFirst)
	f.mu.Unlock()

	if len(seen) == 0 || slices.Contains(seen, false) {
		t.Fatalf("the drop reached nft before its guest was booked lost: %v", seen)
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

	if n := closesWritten(f, bridgeTable, guestTap); n == 0 {
		t.Fatal("the next sweep did not close it")
	}

	// THE DETACH'S OWN REMOVAL: the failed restore before it took off what it wrote.
	before := len(f.allScripts())

	h.Detach(t.Context(), guestKey)

	removed := false
	for _, s := range f.allScripts()[before:] {
		removed = removed || strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey)
	}

	if !removed {
		t.Fatal("its detach did not take its rules off")
	}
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
		closedTables(t, f, guestTap)

		h := aHost(t, f)
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || !a.lost || !a.unproved {
			t.Fatalf("rules with no record are not lost on the inventory's word: %+v", a)
		}

		if n := closesWritten(f, bridgeTable, guestTap); n != 1 {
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
		closedTables(t, f, guestTap)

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
		// dispatched is the interface its rules dispatch, its record's or another.
		dispatched string
		// cutOff says its recorded interface still has its port's cut-off, which is no ingress.
		cutOff bool
		ending bool
	}{
		{"rules gone", false, guestTap, false, true},
		{"rules in force", true, guestTap, false, false},
		{"its interface no longer dispatched", true, "bt-9", false, true},
		{"only its cut-off left on its interface", true, "bt-9", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.denyHeld = c.denyHeld
			aFoundGuest(f, 0xb1e70009)
			f.guests = `{"nftables":[{"map":{"elem":[["` + c.dispatched + `",{"jump":{"target":"job_` + guestKey +
				`"}}]]}}]}`

			if c.cutOff {
				f.ports = `{"nftables":[{"map":{"elem":[["` + guestTap + `",{"jump":{"target":"fwd_` + guestKey +
					`"}}]]}}]}`
			}

			// ITS BRIDGE TABLE AS FOUND: its element, a job chain of its list's, and its deny chain if held.
			bridge := `{"table":{"family":"bridge","name":"billet_egress"}},` +
				`{"map":{"name":"guests","elem":[["` + c.dispatched + `",{"jump":{"target":"job_` + guestKey + `"}}]]}},` +
				`{"rule":{"chain":"job_` + guestKey + `"}},{"rule":{"chain":"job_` + guestKey + `"}}`
			if c.denyHeld {
				bridge += `,{"rule":{"chain":"deny_` + guestKey + `"}}`
			}

			bridge += "," + strings.Join(baseChains("bridge billet_egress"), ",") + `,{"rule":{"chain":"prerouting"}}`

			f.tableListing = func(call string) string {
				if strings.Contains(call, "bridge billet_egress") {
					return `{"nftables":[` + bridge + `]}`
				}

				return `{"nftables":[]}`
			}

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

			if n := closesWritten(f, bridgeTable, guestTap); n != 1 {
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
	closedTables(t, f, guestTap)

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

	if closesWritten(f, bridgeTable, guestTap) == 0 || closesWritten(f, routedTable, veth) == 0 {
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
	closedTables(t, f, guestTap)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestTap); n != 1 {
		t.Fatalf("closed %d times", n)
	}

	f.mu.Lock()
	f.tableListing = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if n := closesWritten(f, bridgeTable, guestTap); n != 2 {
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

	if closesWritten(f, bridgeTable, guestTap) == 0 {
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
	closedTables(t, f, veth)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost || a.Kind != Routed {
		t.Fatalf("a workspace whose rules could not go back is not lost: %+v", a)
	}

	if closesWritten(f, routedTable, veth) != 1 {
		t.Fatal("the workspace was not closed")
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a workspace", got)
	}
}

// A LOST GUEST THAT HAS GONE WITH NO RECORD TO NAME IT GOES BACK TO WHAT WAS FOUND, its rules and its
// interface still booked, for the proof found rules need (#1296): nothing is left with no owner.
func TestALostGuestThatHasGoneWithNoRecordIsFoundAgain(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	aFoundGuest(f, 0xb1e70009)
	closedTables(t, f, guestTap)

	h := aHost(t, f)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	h.Reconcile(t.Context(), map[string]bool{})

	if f := h.foundOnStart[guestKey]; f == nil || f.lost {
		t.Fatalf("a lost guest that has gone with no record is not found again: %+v", f)
	}

	if h.byIface[guestTap] != guestKey {
		t.Fatalf("its interface is booked to %q", h.byIface[guestTap])
	}
}

// A JOB OWED ITS END STAYS OWED ACROSS A RESTART (#1450): the next process serves it again, its rules
// put back, and still names it, from the file beside its record; its removal takes the file.
func TestAnOwedEndOutlivesTheProcess(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.writeFile(aGuest(), listed(t, "example.com"), 0xb1e70005); err != nil {
		t.Fatal(err)
	}

	failInstalls(f)
	closedTables(t, f, guestTap)
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v", got)
	}

	h.Close()

	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()
	aFoundGuest(f, 0xb1e70005)

	next := NewHost(h.stateDir, h.log, WithRunner(f.run), WithExclusionFile(h.owner.path),
		WithLinkProbe(func(string) (bool, error) { return true, nil }),
		WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }),
		WithLocalAddresses(func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }),
		WithLinkRoutes(func() ([]netip.Prefix, error) { return nil, nil }),
		WithConnectionForget(func(uint32) error { return nil }))
	t.Cleanup(next.Close)
	next.Prepare(t.Context())
	next.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := next.live[guestKey]; a == nil || a.lost || a.fwd == nil {
		t.Fatalf("the next process did not serve it: %+v", a)
	}

	if got := next.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v in the next process, want its end still owed", got)
	}

	next.Detach(t.Context(), guestKey)

	if marked, err := next.endMarked(guestKey); err != nil || marked {
		t.Fatal("the owed end outlived its guest's removal")
	}
}

// A SERVED JOB WHOSE OWN RULES ARE WHOLE IS NEVER ENDED FOR ANOTHER'S DAMAGE: closed while the host's
// addresses cannot be read, since its tables are not whole, but its own path stands, so nothing says its
// list was not in force.
func TestAJobWhoseOwnPathIsWholeIsNotEnded(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)

	var unreadable bool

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

	mark := h.live[guestKey].mark

	// ITS OWN PATH WHOLE, THE NAT TABLE GONE.
	f.mu.Lock()
	f.tableListing = func(call string) string {
		if strings.Contains(call, "bridge billet_egress") {
			return anEnforcingListing(call, mark)
		}

		if strings.Contains(call, "inet billet_egress_routed") {
			return anEnforcingListing(call, mark)
		}

		return `{"nftables":[]}`
	}
	f.mu.Unlock()

	unreadable = true

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a job whose own rules stood", got)
	}
}

// A RECORD THAT NAMES NO LIST AND NO WHOLE BRIDGE GUEST NEVER OPENS ONE (#1450): a record whose fields are
// missing reads as open and of no kind, and handing such a guest back would take off what kept it closed.
func TestAnIncompleteRecordOpensNothing(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	closedTables(t, f, guestTap)

	h := aHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	data := `{"schema":1,"key":"` + guestKey + `"}`
	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest with an incomplete record is not lost: %+v", a)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey) {
			t.Fatalf("its rules were handed back:\n%s", s)
		}
	}
}

// A BRIDGE RECORD FOUND ON A ROUTED DISPATCH IS NEVER SERVED THERE (#1450): a bridge port's frames never
// reach the routed table, so its list there would refuse nothing.
func TestABridgeRecordOnARoutedDispatchIsLost(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a bridge record on a routed dispatch was served: %+v", a)
	}

	if closesWritten(f, bridgeTable, guestTap) == 0 || closesWritten(f, routedTable, veth) == 0 {
		t.Fatal("not closed on its record's interface and its dispatch")
	}
}

// A BRIDGE PORT'S CUT-OFF IS ONLY EVER A LIST'S: a guest found with one and no record, its deny chain
// gone, is lost, never handed back open (#1450).
func TestAPortsCutOffIsAListsEvidence(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.ports = `{"nftables":[{"map":{"elem":[["` + guestTap + `",{"jump":{"target":"fwd_` + guestKey + `"}}]]}}]}`
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a listed bridge guest's rules with no record were not closed: %+v", a)
	}

	// AND NO PROOF ITS JOB HAD A LIST TO BREAK: a cut-off is what this node's own close writes, so its
	// ingress open again owes nothing.
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v on a cut-off's evidence alone", got)
	}
}

// A FAILED ADOPTION GIVES BACK THE MARK IT TOOK, so a guest retried at every sweep holds no more marks
// than it did (#1450).
func TestAFailedAdoptionGivesItsMarkBack(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	f.guests = `{"nftables":[{"map":{"elem":[["` + guestTap + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	h.locals = func() ([]netip.Prefix, error) { return nil, errors.New("no addresses") }

	held := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()

		return len(h.slots)
	}

	before := held()

	for range 3 {
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})
	}

	if got := held(); got != before {
		t.Fatalf("marks held: %d, want %d: each failed adoption kept the one it took", got, before)
	}
}

// ONE INTERFACE THE KERNEL REFUSES NEVER KEEPS ANOTHER OPEN: each is closed in a transaction of its own.
func TestALostGuestIsClosedOnEachInterfaceApart(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, `guests { "`+veth+`" : jump job_`) {
			return errors.New("Error: Could not process rule: File exists")
		}

		return nil
	}

	h := aHost(t, f)
	keepFile(t, h, Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("10.236.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")},
		listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, guestTap) == 0 {
		t.Fatal("a refused interface kept the other open")
	}
}

// A LOST GUEST WHOSE RECORD READS ONLY LATER IS CLOSED ON THE INTERFACE IT NAMES TOO, whether or not it can
// then be served: a record a first loss could not read may name another interface than its rules did.
func TestALostGuestIsClosedOnTheInterfaceItsRecordNamesOnceItReads(t *testing.T) {
	t.Parallel()

	const tap = "bt-2"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	path := filepath.Join(h.stateDir, guestKey+recordSuffix)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	other := aGuest()
	other.Interface = tap
	keepFile(t, h, other, listed(t, "example.com"))
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, tap) == 0 {
		t.Fatal("not closed on the interface its record names")
	}
}

// A GUEST THIS PROCESS CLOSED WHILE SERVING IT IS CLOSED AGAIN WHEN THE TABLES CANNOT BE LISTED: its drop is
// all it may have, and nothing proves it is still there.
func TestAGuestClosedWhileServedIsClosedAgainWhenNothingCanBeRead(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	before := closesWritten(f, bridgeTable, guestTap)
	if before == 0 {
		t.Fatal("not closed when its rules could not be written")
	}

	f.mu.Lock()
	f.tableListing = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, guestTap) <= before {
		t.Fatal("a guest closed while served was not closed again when nothing could be read")
	}
}

// A RECORD WHOSE LISTED FIELD IS MISSING READS AS OPEN, AND ITS LIST SAYS OTHERWISE: it never hands a
// closed guest's rules back (#1450).
func TestARecordMissingItsListedFieldIsNeverHandedBack(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	closedTables(t, f, guestTap)

	h := aHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	data := `{"schema":1,"key":"` + guestKey + `","interface":"` + guestTap + `","kind":"bridge-port",` +
		`"network":"billet0","allow":["example.com"]}`
	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a record naming a list with its listed field missing was handed back: %+v", a)
	}
}

// A RECOVERY NEVER SERVES A GUEST ON AN INTERFACE ANOTHER GUEST HOLDS: its rules there would take that
// guest's dispatch (#1450).
func TestARecoveryNeverTakesAnotherGuestsInterface(t *testing.T) {
	t.Parallel()

	const taken = "bt-5"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	other := Attachment{Key: "billet-other", Interface: taken, Network: "billet0", Kind: BridgePort}
	mine := aGuest()
	mine.Interface = taken
	keepFile(t, h, mine, listed(t, "example.com"))
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), other, listed(t, "example.org")); err != nil {
		t.Fatal(err)
	}

	h.Reconcile(t.Context(), map[string]bool{guestKey: true, other.Key: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest whose record names another's interface was served: %+v", a)
	}

	if h.byIface[taken] != other.Key {
		t.Fatalf("the other guest's interface is booked to %q", h.byIface[taken])
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, `{ "`+taken+`" : jump job_`+guestKey) {
			t.Fatalf("rules for it were put on another guest's interface:\n%s", s)
		}
	}
}

// A CUT-OFF THE KERNEL REFUSES NEVER TAKES THE DROP WITH IT: the drop of what the guest sends goes in a
// transaction of its own (#1450).
func TestARefusedCutOffLeavesTheDropInForce(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "redirect to :") || strings.Contains(script, `ports { "`+guestTap+`" : jump fwd_`) {
			return errors.New("Error: Could not process rule: File exists")
		}

		return nil
	}
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, guestTap) == 0 {
		t.Fatal("a refused cut-off took the drop with it")
	}
}

// A JOB CLOSED WHILE ITS OWN RULES STOOD IS NOT ENDED AT THE NEXT SWEEP FOR THE DROP THIS PROCESS WROTE,
// and is once that drop has gone too: its own state is judged as it is now (#1450).
func TestAClosedJobIsEndedOnlyWhenItsDropGoes(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	mark := h.live[guestKey].mark

	// THE NAT TABLE GONE, ITS OWN PATH WHOLE, ITS RULES REFUSED: closed, no end owed.
	f.mu.Lock()
	f.tableListing = func(call string) string {
		if strings.Contains(call, "ip billet_egress_nat") {
			return `{"nftables":[]}`
		}

		return anEnforcingListing(call, mark)
	}
	f.mu.Unlock()
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.closedByUs {
		t.Fatalf("not closed: %+v", a)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v after the first sweep", got)
	}

	// ITS DROP IN FORCE, ITS CUT-OFF NOT: it sends nothing, so still no end owed.
	closedTables(t, f, guestTap)

	f.mu.Lock()
	closed := f.tableListing
	f.tableListing = func(call string) string {
		listing := closed(call)
		if !strings.Contains(call, "bridge billet_egress") {
			return listing
		}

		var doc struct {
			Nftables []map[string]any `json:"nftables"`
		}
		if err := json.Unmarshal([]byte(listing), &doc); err != nil {
			t.Error(err)

			return listing
		}

		doc.Nftables = slices.DeleteFunc(doc.Nftables, func(e map[string]any) bool {
			m, ok := e["map"].(map[string]any)

			return ok && m["name"] == "ports"
		})

		out, err := json.Marshal(doc)
		if err != nil {
			t.Error(err)
		}

		return string(out)
	}
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v while the drop this process wrote stood", got)
	}

	// THE DROP GONE TOO: open, its rules not to be put back, its end owed.
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v once its drop had gone", got)
	}
}

// AN OWED END IN THE STATE DIRECTORY IS NAMED WHETHER OR NOT ANYTHING BOOKS ITS GUEST, and goes once an
// inventory proves its guest gone and nothing books it (#1450).
func TestAMarkedEndIsNamedUntilItsGuestHasGone(t *testing.T) {
	t.Parallel()

	const ghost = "billet-ghost"

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := os.WriteFile(filepath.Join(h.stateDir, ghost+endSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := h.Ending(); !slices.Equal(got, []string{ghost}) {
		t.Fatalf("Ending() = %v, want the marked guest", got)
	}

	h.Reconcile(t.Context(), map[string]bool{ghost: true})

	if got := h.Ending(); !slices.Equal(got, []string{ghost}) {
		t.Fatalf("Ending() = %v while it runs", got)
	}

	h.Reconcile(t.Context(), map[string]bool{})

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v once its guest had gone", got)
	}
}

// A MARK GIVEN TO nft STAYS THE GUEST'S WHEN nft FAILS: its rules may hold it, and each retry takes no
// other (#1450).
func TestAnAdoptionsMarkGivenToNftIsKept(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	f.guests = `{"nftables":[{"map":{"elem":[["` + guestTap + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	closedTables(t, f, guestTap)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	failInstalls(f)

	held := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()

		return len(h.slots)
	}

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || !a.lost || !validMark(a.pendingMark) {
		t.Fatalf("a guest whose install failed does not keep the mark it was given: %+v", a)
	}

	after := held()

	for range 2 {
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})
	}

	if got := held(); got != after {
		t.Fatalf("marks held: %d, want %d", got, after)
	}
}

// A STALE ELEMENT IN THE OTHER TABLE NEVER DECIDES WHERE A GUEST IS SERVED: a workspace's record whose
// own interface dispatches in the routed table is served there (#1450).
func TestAStaleDispatchInTheOtherTableDoesNotKeepAGuestLost(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.denyHeld = true

	h := aHost(t, f)
	keepFile(t, h, Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")},
		listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || a.lost || a.Kind != Routed || a.fwd == nil {
		t.Fatalf("a workspace dispatched in its own table was not served there: %+v", a)
	}
}

// A ROUTED GUEST'S DROP WITH NO RECORD BEHIND IT STAYS CLOSED ACROSS A RESTART: only this node writes that
// drop, and it is proved at every sweep (#1450).
func TestAClosedRoutedGuestWithNoRecordStaysClosed(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	f.guests = anEmptyMap
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	closedTables(t, f, veth)

	h := aHost(t, f)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost || !a.unproved {
		t.Fatalf("a routed drop with no record was not kept closed: %+v", a)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "delete chain inet billet_egress_routed job_"+guestKey) {
			t.Fatalf("its drop was taken off:\n%s", s)
		}
	}
}

// A RESTORE NEVER PUTS A GUEST'S RULES ON AN INTERFACE ANOTHER GUEST HOLDS, whose dispatch they would
// take: the guest is lost instead, and the other's booking stands (#1450).
func TestARestoreNeverTakesAnotherGuestsInterface(t *testing.T) {
	t.Parallel()

	const taken = "bt-5"

	f := newFakeNft()
	h := preparedHost(t, f)
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	other := Attachment{Key: "billet-other", Interface: taken, Network: "billet0", Kind: BridgePort}
	if err := h.Attach(t.Context(), other, listed(t, "example.org")); err != nil {
		t.Fatal(err)
	}

	mine := aGuest()
	mine.Interface = taken
	keepFile(t, h, mine, listed(t, "example.com"))

	h.Reconcile(t.Context(), map[string]bool{guestKey: true, other.Key: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest whose record names another's interface was restored: %+v", a)
	}

	if h.byIface[taken] != other.Key {
		t.Fatalf("the other guest's interface is booked to %q", h.byIface[taken])
	}
}

// A TABLE WITH FLAGS ENFORCES NOTHING: a dormant one lists its chains while no hook runs them, so a
// served guest's rules are written again over it (#1450).
func TestAFlaggedTableIsNoListInForce(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	mark := h.live[guestKey].mark

	f.mu.Lock()
	f.tableListing = func(call string) string {
		listing := anEnforcingListing(call, mark)
		if strings.Contains(call, "bridge billet_egress") {
			listing = strings.Replace(listing, `{"nftables":[`, `{"nftables":[{"table":{"flags":"ifname"}},`, 1)
		}

		return listing
	}
	f.mu.Unlock()

	before := len(f.allScripts())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	written := false
	for _, s := range f.allScripts()[before:] {
		written = written || strings.Contains(s, "add rule bridge billet_egress deny_"+guestKey)
	}

	if !written {
		t.Fatal("a guest whose table carries flags was taken for one whose list is in force")
	}
}

// A RECORD THAT DOES NOT NAME WHETHER IT IS A LIST IS NO RECORD BILLET WROTE: read as open it would hand
// a list's rules back, so it is unreadable, and its guest lost (#1450).
func TestARecordThatDoesNotNameItsListIsUnreadable(t *testing.T) {
	t.Parallel()

	for _, data := range []string{
		`{"schema":1,"key":"` + guestKey + `","interface":"` + guestTap + `","kind":"bridge-port","network":"billet0"}`,
		`{"schema":1,"key":"` + guestKey + `","interface":"` + guestTap + `","kind":"bridge-port","network":"billet0",` +
			`"listed":null}`,
	} {
		if _, err := parseRecord([]byte(data), guestKey); err == nil {
			t.Errorf("%s read as a record", data)
		}
	}

	if _, err := parseRecord([]byte(`{"schema":1,"key":"`+guestKey+`","interface":"`+guestTap+
		`","kind":"bridge-port","network":"billet0","listed":false}`), guestKey); err != nil {
		t.Errorf("an open guest's record did not read: %v", err)
	}
}

// A LOST CI JOB OPEN AGAIN, ITS DROP'S DISPATCH GONE, IS OWED ITS END, though it was lost with its list's
// rules in force: what it did once open cannot pass for a run under its list (#1450).
func TestALostJobOpenAgainIsOwedItsEnd(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	aFoundGuest(f, 0xb1e70009)
	closedTables(t, f, guestTap)

	h := aHost(t, f)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v with its list's rules in force", got)
	}

	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v once its drop had gone", got)
	}
}

// A FOUND JOB WHOSE OWN CHAIN WAS EMPTIED IS OWED ITS END, though its element and its deny chain stand:
// an empty job chain falls through to accept (#1450).
func TestAFoundJobWithAnEmptiedChainIsOwedItsEnd(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	aFoundGuest(f, 0xb1e70009)
	f.tableListing = func(call string) string {
		if strings.Contains(call, "bridge billet_egress") {
			return `{"nftables":[{"table":{"family":"bridge","name":"billet_egress"}},` +
				`{"map":{"name":"guests","elem":[["` + guestTap + `",{"jump":{"target":"job_` + guestKey + `"}}]]}},` +
				`{"rule":{"chain":"deny_` + guestKey + `"}}]}`
		}

		return `{"nftables":[]}`
	}

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
		t.Fatalf("Ending() = %v for a job whose own chain was emptied", got)
	}
}

// A CLOSE nft REFUSED IS NO CLOSE: the job's own rules stood, and the next failed repair owes no end for
// a drop that never went in (#1450).
func TestARefusedCloseOwesNoEnd(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	mark := h.live[guestKey].mark

	f.mu.Lock()
	f.tableListing = func(call string) string {
		if strings.Contains(call, "ip billet_egress_nat") {
			return `{"nftables":[]}`
		}

		return anEnforcingListing(call, mark)
	}
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "redirect to :") || strings.Contains(script, "job_"+guestKey+" drop") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
	f.mu.Unlock()

	for range 2 {
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})
	}

	if a := h.live[guestKey]; a == nil || a.closedByUs {
		t.Fatalf("a close nft refused reads as written: %+v", a)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a job whose own rules stood", got)
	}
}

// ONLY THE EMPTY FILE AN OWED END IS KEPT IN NAMES A JOB: anything else at its name names none (#1450).
func TestOnlyAnOwedEndsOwnFileNamesAJob(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := os.WriteFile(filepath.Join(h.stateDir, "billet-full"+endSuffix), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(h.stateDir, "billet-dir"+endSuffix), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, "billet-owed"+endSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := h.Ending(); !slices.Equal(got, []string{"billet-owed"}) {
		t.Fatalf("Ending() = %v, want only the empty file's guest", got)
	}
}

// A TABLE THE DROP DOES NOT NEED NEVER KEEPS IT OUT: a nat table nft refuses leaves a lost guest closed
// all the same (#1450).
func TestADropNeedsOnlyItsOwnTables(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "add table ip billet_egress_nat") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, guestTap) == 0 {
		t.Fatal("a nat table nft refused kept a lost guest's drop out")
	}
}

// A JOB FOUND UNDER THE DROP THIS NODE WRITES WAS CLOSED, NOT OPEN: a failed adoption owes it no end for
// that (#1450).
func TestAJobFoundClosedIsNotOwedItsEnd(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	closedTables(t, f, guestTap)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("not lost: %+v", a)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a job found closed", got)
	}
}

// AN OPEN RECORD THAT NAMES A LIST, OR NO KIND OR INTERFACE BILLET WRITES, IS NO RECORD (#1450): read as
// open it would serve a list's guest open.
func TestAnOpenRecordNamingAListIsUnreadable(t *testing.T) {
	t.Parallel()

	for _, data := range []string{
		`{"schema":2,"key":"` + guestKey + `","interface":"bw-3","kind":"routed","network":"bw-3","listed":false,` +
			`"allow":["example.com"],"gateway":"10.236.0.1/30","upstream":"10.9.0.1:53"}`,
		`{"schema":1,"key":"` + guestKey + `","interface":"bt-7","kind":"other","network":"billet0","listed":false}`,
		`{"schema":1,"key":"` + guestKey + `","interface":"bt 7","kind":"bridge-port","network":"billet0","listed":false}`,
	} {
		if _, err := parseRecord([]byte(data), guestKey); err == nil {
			t.Errorf("%s read as a record", data)
		}
	}
}

// A SERVED GUEST WHOSE CLOSE nft REFUSED IS CLOSED AGAIN WHEN NOTHING CAN BE LISTED: the close is owed
// whether or not it went in (#1450).
func TestARefusedServedCloseIsTriedAgainWhenNothingCanBeRead(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "redirect to :") || strings.Contains(script, "job_"+guestKey+" drop") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || a.closedByUs || !a.closing {
		t.Fatalf("a close nft refused is not owed: %+v", a)
	}

	f.mu.Lock()
	f.tableListing = nil
	f.refuse = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if closesWritten(f, bridgeTable, guestTap) == 0 {
		t.Fatal("an owed close was not tried again when nothing could be read")
	}
}

// A KEPT OWED END WHOSE FILE HAS GONE IS WRITTEN AGAIN: a restart would forget it (#1450).
func TestAnOwedEndsFileIsKept(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	a := &attached{Attachment: aGuest()}
	h.oweEnd(a)

	h.mu.Lock()
	h.live[guestKey] = a
	h.mu.Unlock()

	path := filepath.Join(h.stateDir, guestKey+endSuffix)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	h.lifecycle.Lock()
	h.keepEnds(map[string]bool{guestKey: true})
	h.lifecycle.Unlock()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("an owed end's file that went was not written again: %v", err)
	}
}

// A GUEST WITH NO RECORD WHOSE DENY CHAIN IS IN THE OTHER TABLE IS A LIST'S, its stale element in the
// first table notwithstanding: lost, never removed on its device's word (#1450).
func TestADenyChainInTheOtherTableIsAListsEvidence(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.refuse = func(_ string, args []string) error {
		// THE BRIDGE TABLE HOLDS NO DENY CHAIN; THE ROUTED ONE DOES.
		if strings.Contains(strings.Join(args, " "), "chain bridge billet_egress deny_") {
			return errors.New("Error: No such file or directory")
		}

		return nil
	}
	f.denyHeld = true

	h := aHost(t, f)
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a guest whose deny chain is in the other table was not kept closed: %+v", a)
	}
}

// A MARK AN ADOPTION GAVE nft IS NOT THE GUEST'S: an open routed guest whose rules may not carry it is
// quarantined with its whole drop, as one with no mark is (#1450).
func TestASubmittedAdoptionsMarkIsNotTheGuests(t *testing.T) {
	t.Parallel()

	const veth = "bw-3"

	f := newFakeNft()
	f.guests = anEmptyMap
	f.routedGuests = `{"nftables":[{"map":{"elem":[["` + veth + `",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.tableListing = func(string) string { return `{"nftables":[]}` }

	h := aHost(t, f)
	keepFile(t, h, Attachment{Key: guestKey, Interface: veth, Network: veth, Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/30"), Upstream: netip.MustParseAddrPort("10.9.0.1:53")}, Observe())
	h.Prepare(t.Context())
	failInstalls(f)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.foundOnStart[guestKey]
	if a == nil || !validMark(a.pendingMark) {
		t.Fatalf("a submitted adoption's mark was not kept for its guest: %+v", a)
	}

	// ITS QUARANTINE CLOSES IT WHOLE, nothing proving its rules carry any mark.
	scriptWith(t, f, "add rule inet billet_egress_routed job_"+guestKey+" drop")
}

// A GUEST'S OLD DNS CONNECTIONS GO BEFORE ITS RULES OPEN IT AGAIN (#1450): their translation names a
// resolver port another guest's resolver can hold by then.
func TestAnAdoptionForgetsConnectionsBeforeItOpens(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.denyHeld = true

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())

	forgottenAt := -1

	f.mu.Lock()
	f.onScript = func(script string) {
		if strings.Contains(script, "redirect to :") && forgottenAt < 0 {
			forgottenAt = len(f.forgotten)
		}
	}
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	f.mu.Lock()
	defer f.mu.Unlock()

	if forgottenAt < 0 || !slices.Contains(f.forgotten[:forgottenAt], uint32(0xb1e70009)) {
		t.Fatal("its rules went in before its old connections were deleted")
	}

	// AND AGAIN AFTER: a query between the two can have made a translation under an old redirect.
	if !slices.Contains(f.forgotten[forgottenAt:], uint32(0xb1e70009)) {
		t.Fatal("connections made while its rules went in were not deleted")
	}
}
