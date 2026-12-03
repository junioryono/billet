package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var cephNet = []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}

// The guard's rules as nft 1.0.9 lists them (measured 2026-11-30): the storage rule,
// excluding the guest networks (the test host's gateway, 127.0.0.1/8, among them);
// the drop of unmarked storage traffic; and the accept of established flows it must
// come before.
const (
	storageRule = `{"rule":{"comment":"` + StorageRuleComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":2984771584}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"!=","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":{"set":[` +
		`{"prefix":{"addr":"127.0.0.0","len":8}},{"prefix":{"addr":"172.31.0.0","len":24}}]}}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},` +
		`{"accept":null}]}}`
	unmarkedRule = `{"rule":{"comment":"` + StorageUnmarkedComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},"right":2984771584}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"!=","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":{"set":[` +
		`{"prefix":{"addr":"127.0.0.0","len":8}},{"prefix":{"addr":"172.31.0.0","len":24}}]}}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	establishedRule = `{"rule":{"expr":[{"match":{"op":"in","left":{"ct":{"key":"state"}},` +
		`"right":["established","related"]}},{"accept":null}]}}`
	guardRule0 = `{"rule":{"comment":"` + GuardRuleComment + `"}}`
)

// guardOf is a guard chain's listing holding rules, in order.
func guardOf(rules ...string) string {
	return `{"nftables":[` + strings.Join(rules, ",") + `]}`
}

// guardWithStorage is the guard's input chain, and guardForwardOf its forward chain
// with unmarked as its drop of unmarked storage traffic, each in the order the role
// writes them (network.nft.j2).
var guardWithStorage = guardOf(guardRule0, storageRule)

func guardForwardOf(unmarked string) string {
	return guardOf(guardRule0, unmarked, establishedRule, storageRule)
}

// storageSetOf is the guard's storage_v4 set holding elems, as nft 1.0.9 lists them.
func storageSetOf(elems string) string {
	return `{"nftables":[{"metainfo":{"version":"1.0.9"}},{"set":{"family":"inet","name":"storage_v4",` +
		`"table":"billet_guard","type":"ipv4_addr","flags":["interval"],"elem":[` + elems + `]}}]}`
}

// guardAdmitting is a fake whose guard admits the storage mark to 10.20.0.0/24.
func guardAdmitting() *fakeNft {
	f := newFakeNft()
	f.guard = guardWithStorage
	f.guardForward = guardForwardOf(unmarkedRule)
	f.storageSet = storageSetOf(`{"prefix":{"addr":"10.20.0.0","len":24}}`)

	return f
}

func withStorage(t *testing.T, p *Policy, nets ...netip.Prefix) *Policy {
	t.Helper()

	q, err := p.WithStorage(nets)
	if err != nil {
		t.Fatalf("WithStorage: %v", err)
	}

	return q
}

// A STORAGE NETWORK IS A LISTED GUEST'S ONLY, AND ONLY AN IPv4 NETWORK.
func TestAStorageNetworkIsReachedOnlyByAListedGuest(t *testing.T) {
	t.Parallel()

	if _, err := Observe().WithStorage(cephNet); err == nil {
		t.Error("an open guest was given a storage network, whose rules its node's restart would take off")
	}

	for name, nets := range map[string][]netip.Prefix{
		"none":      nil,
		"ipv6":      {netip.MustParsePrefix("fd00::/64")},
		"host bits": {netip.MustParsePrefix("10.20.0.5/24")},
	} {
		if _, err := listed(t, "example.com").WithStorage(nets); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	p := listed(t, "example.com")
	q := withStorage(t, p, cephNet...)

	if len(p.Storage()) != 0 {
		t.Error("WithStorage changed the policy it was called on")
	}

	if !slices.Equal(q.Storage(), cephNet) || !q.Listed() || !q.AllowsName("example.com") {
		t.Errorf("the policy with storage is not the list plus the network: %v", q.Storage())
	}
}

// OVERLAPPING NETWORKS ARE MERGED, because nft refuses an interval set whose members
// overlap, and a guest whose rules nft refused would never launch.
func TestAStorageNetworkMergesWhatOverlaps(t *testing.T) {
	t.Parallel()

	q := withStorage(t, listed(t), netip.MustParsePrefix("10.20.0.0/24"), netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.168.5.0/24"), netip.MustParsePrefix("10.20.0.0/24"))

	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.168.5.0/24")}
	if !slices.Equal(q.Storage(), want) {
		t.Errorf("storage %v, want %v", q.Storage(), want)
	}
}

// A HOME'S MONITORS ARE REACHED ONLY INSIDE THE NETWORK AND ON CEPH'S PORTS.
func TestReachesStorageIsTheNetworkAndCephsPorts(t *testing.T) {
	t.Parallel()

	q := withStorage(t, listed(t), cephNet...)

	for addr, want := range map[string]bool{
		"10.20.0.5:3300": true,
		"10.20.0.5:6789": true,
		"10.20.0.5:6799": false,
		"10.20.0.5:6800": true,
		"10.20.0.5:7568": true,
		"10.20.0.5:7569": false,
		"10.20.0.5:22":   false,
		"10.30.0.5:3300": false,
	} {
		if got := q.ReachesStorage([]netip.AddrPort{netip.MustParseAddrPort(addr)}); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}

	if q.ReachesStorage(nil) || listed(t).ReachesStorage([]netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")}) {
		t.Error("no monitors, or a policy with no network, reads as reached")
	}

	// EVERY MONITOR, NOT ANY: one reached and one outside is not a home it can mount.
	if q.ReachesStorage([]netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300"),
		netip.MustParseAddrPort("10.30.0.5:3300")}) {
		t.Error("a home with a monitor outside the network reads as reached")
	}
}

// THE STORAGE RULE MARKS FOR THE GUARD, AND COMES BEFORE THE HOST'S OWN ADDRESSES ARE
// JUDGED, so a monitor on this host is reached by the mark the guard admits.
func TestAGuestsStorageRuleIsMarkedBeforeTheHostIsJudged(t *testing.T) {
	t.Parallel()

	b := binding{
		key: guestKey, iface: guestTap, kind: BridgePort, gateway: netip.MustParsePrefix("172.20.0.1/24"),
		mark: 0xb1e70007, port: 42751, listed: true, storage: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24"),
			netip.MustParsePrefix("10.21.0.0/24")},
		local: []netip.Prefix{netip.MustParsePrefix("172.20.0.1/24"), netip.MustParsePrefix("10.20.0.5/24")},
	}
	s := attachScript(b)

	rule := "ip daddr { 10.20.0.0/24, 10.21.0.0/24 } ip daddr != 172.20.0.0/24 tcp dport { 3300, 6789, 6800-7568 } " +
		"meta mark set 0xb1e80000 accept"

	at := -1

	for _, want := range []string{
		"ip saddr != 172.20.0.0/24 goto deny_" + guestKey,
		"meta mark set 0xb1e70007 accept",
		rule,
		"ip daddr 172.20.0.1 accept",
		"ip daddr { 10.20.0.5 } accept",
	} {
		i := strings.Index(s, want)
		if i <= at {
			t.Fatalf("%q is missing or out of order:\n%s", want, s)
		}

		at = i
	}

	b.storage = nil
	if strings.Contains(attachScript(b), "0xb1e80000") {
		t.Error("a guest without a storage network is marked for the guard")
	}

	if validMark(StorageMark) {
		t.Error("the storage mark is in the range of a guest's DNS marks")
	}
}

// ON A HOST WHOSE GUARD DOES NOT ADMIT THE MARK, A GUEST WITH A STORAGE NETWORK IS
// REFUSED BEFORE ANY RULE IS INSTALLED, and so is one where that cannot be told.
func TestAStorageNetworkIsRefusedWhereTheGuardWouldDropIt(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))
	if err == nil || !strings.Contains(err.Error(), StorageRuleComment) {
		t.Fatalf("Attach did not refuse a guard without the storage rule: %v", err)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "job_"+guestKey) {
			t.Fatalf("rules were installed for a guest that was refused:\n%s", s)
		}
	}

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Errorf("a guest without a storage network was refused by the storage check: %v", err)
	}
}

// THE STORAGE NETWORK IS INSTALLED, KEPT IN THE GUEST'S FILE, AND READ BACK BY THE NEXT
// PROCESS, which puts the same rule back.
func TestAGuestsStorageNetworkIsKeptForTheNextProcess(t *testing.T) {
	t.Parallel()

	f := guardAdmitting()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)
	if !strings.Contains(script, "ip daddr { 10.20.0.0/24 } ip daddr != 127.0.0.0/8 tcp dport { "+StoragePorts+
		" } meta mark set 0xb1e80000 accept") {
		t.Fatalf("the installed rules do not mark the storage network:\n%s", script)
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}

	if !slices.Equal(file.Storage, []string{"10.20.0.0/24"}) {
		t.Fatalf("the file keeps storage %v", file.Storage)
	}

	p, err := policyOf(file)
	if err != nil || !slices.Equal(p.Storage(), cephNet) || !p.Listed() {
		t.Fatalf("the next process reads storage %v, %v", p.Storage(), err)
	}

	// A FILE FROM BEFORE THE FIELD IS A GUEST WITH NONE.
	file.Storage = nil

	if p, err := policyOf(file); err != nil || len(p.Storage()) != 0 {
		t.Errorf("a file without storage reads as %v, %v", p.Storage(), err)
	}

	file.Storage = []string{"not a prefix"}
	if _, err := policyOf(file); err == nil {
		t.Error("an unreadable storage network was restored")
	}
}

// THE ROLE'S GUARD ADMITS THE MARK THESE RULES SET, ON THE PORTS THEY MARK, UNDER THE
// COMMENT checkStorageGuard LOOKS FOR: three facts in two files, pinned together, so
// changing one side alone fails here rather than dropping every home's traffic.
func TestTheRolesGuardAdmitsTheStorageMark(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "ansible_collections", "junioryono", "billet", "roles", "host",
		"templates", "network.nft.j2"))
	if err != nil {
		t.Fatal(err)
	}

	guard := string(raw)

	// THE RULE, ONCE, as the template defines it: the mark, never a guest network, the
	// ports and the comment checkStorageGuard looks for.
	want := fmt.Sprintf(`'iifname @guest_ifaces meta mark %#x ip daddr @storage_v4 ip daddr != { ' ~ billet_guest_nets ~ `+
		`' } tcp dport { %s } accept comment "%s"'`, StorageMark, StoragePorts, StorageRuleComment)
	if strings.Count(guard, want) != 1 {
		t.Fatalf("the role's guard does not define the rule as %q", want)
	}

	// AND IN BOTH CHAINS WHERE IT MUST STAND: ahead of the drop of every guest packet to
	// the host in input, and after the established flows and ahead of the internal drop
	// in forward. Anywhere else it either admits nothing or admits it after a drop.
	const use = "{{ billet_storage_rule }}"

	input, forward := strings.Index(guard, "chain input {"), strings.Index(guard, "chain forward {")
	hostDrop := strings.Index(guard, `counter drop comment "billet guest -> host"`)
	established := strings.Index(guard, "ct state established,related accept")
	internalDrop := strings.Index(guard, `counter drop comment "billet guest -> internal v4"`)
	first, second := strings.Index(guard, use), strings.LastIndex(guard, use)

	placed := input < first && first < hostDrop && hostDrop < forward && established < second && second < internalDrop
	if strings.Count(guard, use) != 2 || input < 0 || forward < 0 || !placed {
		t.Fatalf("the rule is used at %d and %d; input at %d, its drop at %d, forward at %d, established at %d, "+
			"the internal drop at %d", first, second, input, hostDrop, forward, established, internalDrop)
	}

	// AN UNMARKED PACKET TO THE STORAGE NETWORK IS DROPPED BEFORE THE ESTABLISHED FLOWS
	// ARE ACCEPTED: conntrack binds no flow to the interface that opened it.
	unmarked := fmt.Sprintf(`'iifname @guest_ifaces meta mark != %#x ip daddr @storage_v4 ip daddr != { ' ~ `+
		`billet_guest_nets ~ ' } tcp dport { %s } counter drop comment "billet guest storage unmarked"'`,
		StorageMark, StoragePorts)
	const dropUse = "{{ billet_storage_unmarked }}"

	at := strings.Index(guard, dropUse)
	if strings.Count(guard, unmarked) != 1 || strings.Count(guard, dropUse) != 1 || at < forward || at > established {
		t.Fatalf("the unmarked drop is defined %d times and used at %d; forward at %d, established at %d",
			strings.Count(guard, unmarked), at, forward, established)
	}
}

// A RUNNING GUEST WITH A STORAGE NETWORK GETS ITS RULE BACK WHEN A NEW PROCESS ADOPTS
// IT, the way a listed guest gets its list back.
func TestAnAdoptedGuestKeepsItsStorageNetwork(t *testing.T) {
	t.Parallel()

	f := guardAdmitting()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	script := scriptWith(t, f, "flush chain bridge billet_egress job_"+guestKey)
	if !strings.Contains(script, "meta mark set 0xb1e80000 accept") {
		t.Fatalf("the adopted guest's rules have no storage rule:\n%s", script)
	}
}

// regressedForward is a guard's forward chain converged with the previous round's
// collection: the whole storage rule, and no drop of unmarked storage traffic.
var regressedForward = guardOf(guardRule0, establishedRule, storageRule)

// mustCarryNoStorage holds a script that installs the guest's rules to carry its list
// and not its storage mark, and its file to keep the storage network for a guard
// converged since.
func mustCarryNoStorage(t *testing.T, f *fakeNft, h *Host, needle string) {
	t.Helper()

	script := scriptWith(t, f, needle)
	if strings.Contains(script, "meta mark set 0xb1e80000") || !strings.Contains(script, "job_"+guestKey) {
		t.Fatalf("on a guard that no longer proves it, the guest's rules went back with the storage mark:\n%s", script)
	}

	// REFUSED BY THE GUEST'S OWN RULES, ahead of its list and the host's addresses,
	// whatever the guard now holds.
	refuse := "ip daddr { 10.20.0.0/24 } ip daddr != 127.0.0.0/8 tcp dport { " + StoragePorts + " } counter reject with tcp reset"
	at, list := strings.Index(script, refuse), strings.Index(script, "ip daddr @cidr_"+guestKey+" accept")
	gateway := strings.Index(script, "ip daddr 127.0.0.1 accept")

	if at < 0 || list < 0 || gateway < 0 || at > list || at > gateway {
		t.Fatalf("the storage network is not refused ahead of every accept (at %d, list %d, gateway %d):\n%s",
			at, list, gateway, script)
	}

	file, err := h.readFile(guestKey)
	if err != nil || !slices.Equal(file.Storage, []string{"10.20.0.0/24"}) {
		t.Fatalf("the guest's file keeps storage %v, %v; want 10.20.0.0/24", file.Storage, err)
	}
}

// A GUARD CONVERGED SINCE THE GUEST WAS ATTACHED IS PROVED AGAIN BEFORE ITS RULES GO
// BACK, BY EVERY PATH: an adoption, a restore and a reinstall each put a running
// guest's rules back without the storage mark on a guard that no longer proves it.
func TestARunningGuestsRulesGoBackWithoutStorageOnAGuardThatNoLongerProves(t *testing.T) {
	t.Parallel()

	t.Run("adoption", func(t *testing.T) {
		t.Parallel()

		f := guardAdmitting()
		f.guardForward = regressedForward
		aFoundGuest(f, 0xb1e70009)

		h := aHost(t, f)
		keepFile(t, h, aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))
		h.Prepare(t.Context())

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		mustCarryNoStorage(t, f, h, "flush chain bridge billet_egress job_"+guestKey)
	})

	t.Run("restore", func(t *testing.T) {
		t.Parallel()

		f := guardAdmitting()
		f.guardForward = regressedForward
		h := preparedHost(t, f)

		if err := h.writeFile(aGuest(), withStorage(t, listed(t, "example.com"), cephNet...), 0xb1e70005); err != nil {
			t.Fatal(err)
		}

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if h.live[guestKey] == nil {
			t.Fatal("the guest's rules were not restored")
		}

		mustCarryNoStorage(t, f, h, "add chain bridge billet_egress job_"+guestKey)
	})

	t.Run("reinstall", func(t *testing.T) {
		t.Parallel()

		f := guardAdmitting()
		h := preparedHost(t, f)

		if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
			t.Fatal(err)
		}

		before := len(f.allScripts())

		f.mu.Lock()
		f.guardForward = regressedForward
		f.tableListing = func(string) string { return `{"nftables":[]}` }
		f.mu.Unlock()

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		got := f.allScripts()[before:]
		if len(got) != 1 {
			t.Fatalf("scripts = %q, want the guest's rules put back once", got)
		}

		mustCarryNoStorage(t, f, h, got[0])
	})
}

// THE GUARD MUST ADMIT THIS GUEST'S STORAGE NETWORK, BY THE MARK, IN BOTH CHAINS: a
// rule only in input, one that matches another mark, and a set converged with an
// older public_network each leave a guest whose mounts would be dropped, and each is
// refused before any rule is installed; so is a guard nobody can read.
func TestAStorageNetworkTheGuardDoesNotAdmitIsRefused(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*fakeNft){
		"no rule in forward": func(f *fakeNft) {
			f.guardForward = `{"nftables":[{"rule":{"comment":"` + GuardRuleComment + `"}}]}`
		},
		"another mark": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, "2984771584", "2984771585", 1)
		},
		"no accept": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `,{"accept":null}`, `,{"drop":null}`, 1)
		},
		"not the set": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `"right":"@storage_v4"`, `"right":"@internal_v4"`, 1)
		},
		"no guest networks excluded": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `"op":"!=","left":{"payload"`, `"op":"==","left":{"payload"`, 1)
		},
		// THE EXCLUSION IS READ: one that leaves this guest's own network out lets a
		// guest reach another through the storage rule.
		"an exclusion that misses this guest's network": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `{"prefix":{"addr":"127.0.0.0","len":8}},`, ``, 1)
		},
		"an exclusion billet cannot read": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `{"prefix":{"addr":"127.0.0.0","len":8}},`,
				`{"prefix":{"addr":"127.0.0.0","len":8}},{"prefix":{"addr":"::","len":8}},`, 1)
		},
		// THE PREVIOUS ROUND'S GUARD: every part of the storage rule, and no drop of
		// unmarked storage traffic ahead of established flows.
		"no unmarked drop": func(f *fakeNft) { f.guardForward = regressedForward },
		"the unmarked drop after established flows": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, establishedRule, unmarkedRule, storageRule)
		},
		"an unmarked rule that does not drop": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `{"drop":null}`, `{"accept":null}`, 1))
		},
		// COUNTED AND NOT DROPPED, unmarked traffic passes on to the accept of
		// established flows.
		"an unmarked rule that only counts": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `,{"drop":null}`, ``, 1))
		},
		// NARROWED, THE DROP LETS THROUGH WHAT IT DOES NOT MATCH: established traffic
		// past a drop of new connections, another interface, ports it leaves out.
		"an unmarked drop of new connections only": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `{"counter"`,
				`{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":["new"]}},{"counter"`, 1))
		},
		"an unmarked drop on one interface": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `"right":"@guest_ifaces"`, `"right":"bt-7"`, 1))
		},
		"an unmarked drop of some of the ports": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `{"range":[6800,7568]}`, `{"range":[6800,7000]}`, 1))
		},
		"an unmarked drop with no port match": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule,
				`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},`+
					`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},`, ``, 1))
		},
		"an accept before the unmarked drop": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[{"match":{"op":"==","left":{"meta":`+
				`{"key":"iifname"}},"right":"@guest_ifaces"}},{"accept":null}]}}`, unmarkedRule, establishedRule, storageRule)
		},
		// A BASE CHAIN'S RETURN IS ITS POLICY, ACCEPT; a statement billet does not read
		// may be a verdict too.
		"a return before the unmarked drop": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[{"match":{"op":"in","left":{"ct":{"key":"state"}},`+
				`"right":["established","related"]}},{"return":null}]}}`, unmarkedRule, establishedRule, storageRule)
		},
		"a statement billet cannot read before the unmarked drop": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[{"vmap":{"key":{"ct":{"key":"state"}},`+
				`"data":{"set":[["established",{"accept":null}]]}}}]}}`, unmarkedRule, establishedRule, storageRule)
		},
		"an iptables rule before the unmarked drop": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[{"xt":{"type":"target","name":"ACCEPT"}}]}}`,
				unmarkedRule, establishedRule, storageRule)
		},
		// ITS EXCLUSIONS ARE THE GUEST NETWORKS': one the storage rule does not share,
		// or one that holds a whole storage network, exempts daemons from the drop.
		"an unmarked drop excluding the storage network": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, strings.Replace(unmarkedRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`,
				`{"prefix":{"addr":"172.31.0.0","len":24}},{"prefix":{"addr":"10.20.0.0","len":24}}`, 1), establishedRule,
				strings.Replace(storageRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`,
					`{"prefix":{"addr":"172.31.0.0","len":24}},{"prefix":{"addr":"10.20.0.0","len":24}}`, 1))
		},
		"an unmarked drop excluding what the storage rule does not": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`,
				`{"prefix":{"addr":"172.31.0.0","len":24}},{"prefix":{"addr":"10.20.0.128","len":25}}`, 1))
		},
		"a jump before the unmarked drop": func(f *fakeNft) {
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[{"jump":{"target":"elsewhere"}}]}}`, unmarkedRule,
				establishedRule, storageRule)
		},
		"an unmarked rule that matches the mark": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `"op":"!=","left":{"meta"`, `"op":"==","left":{"meta"`, 1))
		},
		"the mark compared otherwise": func(f *fakeNft) {
			f.guard = strings.Replace(guardWithStorage, `"op":"==","left":{"meta":{"key":"mark"}}`,
				`"op":"!=","left":{"meta":{"key":"mark"}}`, 1)
		},
		"a smaller network": func(f *fakeNft) {
			f.storageSet = storageSetOf(`{"prefix":{"addr":"10.20.0.0","len":25}}`)
		},
		"another network": func(f *fakeNft) {
			f.storageSet = storageSetOf(`{"prefix":{"addr":"10.30.0.0","len":24}}`)
		},
		"no set": func(f *fakeNft) { f.storageSet = "" },
		// COULD NOT TELL: a table nft would not list is no proof it admits anything, and
		// nft answers a missing table as it answers a missing set.
		"the table unreadable": func(f *fakeNft) {
			f.refuse = func(_ string, args []string) error {
				if strings.Contains(strings.Join(args, " "), "list table inet billet_guard") {
					return errors.New("Error: Could not process rule")
				}

				return nil
			}
		},
		"no table": func(f *fakeNft) { f.guardTable = "-" },
		// ONLY A HOOKED CHAIN FILTERS, AND ONLY IN A TABLE NOT SWITCHED OFF.
		"forward on no hook": func(f *fakeNft) {
			f.guardTable = strings.Replace(composed(f), `"name":"forward","type":"filter","hook":"forward","prio":0,`+
				`"policy":"accept"`, `"name":"forward"`, 1)
		},
		"input on the forward hook": func(f *fakeNft) {
			f.guardTable = strings.Replace(composed(f), `"name":"input","type":"filter","hook":"input"`,
				`"name":"input","type":"filter","hook":"forward"`, 1)
		},
		"a table switched off": func(f *fakeNft) {
			// AS nft 1.0.9 LISTS A DORMANT TABLE: its own name in flags (measured 2026-11-30).
			f.guardTable = strings.Replace(composed(f), `"name":"billet_guard","handle":3}`,
				`"name":"billet_guard","handle":3,"flags":"billet_guard"}`, 1)
		},
		// TOGETHER, NOT ONE BY ONE: two halves exempt the whole network, though each
		// is a network the storage rule excludes too and neither covers it alone.
		"an unmarked drop whose exclusions together cover the storage network": func(f *fakeNft) {
			halves := `{"prefix":{"addr":"172.31.0.0","len":24}},{"prefix":{"addr":"10.20.0.0","len":25}},` +
				`{"prefix":{"addr":"10.20.0.128","len":25}}`
			f.guardForward = guardOf(guardRule0,
				strings.Replace(unmarkedRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, halves, 1), establishedRule,
				strings.Replace(storageRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, halves, 1))
		},
		"an unmarked drop whose exclusions meet across the storage network": func(f *fakeNft) {
			halves := `{"prefix":{"addr":"172.31.0.0","len":24}},{"range":["10.20.0.0","10.20.0.99"]},` +
				`{"range":["10.20.0.100","10.20.0.255"]}`
			f.guardForward = guardOf(guardRule0,
				strings.Replace(unmarkedRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, halves, 1), establishedRule,
				strings.Replace(storageRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, halves, 1))
		},
		"an unmarked drop over a rate": func(f *fakeNft) {
			f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `{"counter"`,
				`{"limit":{"rate":1,"burst":5,"per":"second","inv":true}},{"counter"`, 1))
		},
		"an element billet cannot read": func(f *fakeNft) {
			f.storageSet = storageSetOf(`{"prefix":{"addr":"10.20.0.0","len":24}},{"elem":{"val":"x"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := guardAdmitting()
			edit(f)
			h := preparedHost(t, f)

			err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))
			if err == nil {
				t.Fatal("Attach accepted a storage network the guard does not admit")
			}

			// REFUSED FOR THE REASON THE CASE NAMES, not one an earlier check found first.
			want, named := guardRefusals[name]
			if !named {
				t.Fatalf("no reason is named for %q", name)
			}

			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refused for another reason: %v\nwant a refusal saying %q", err, want)
			}

			for _, s := range f.allScripts() {
				if strings.Contains(s, "job_"+guestKey) {
					t.Fatalf("rules were installed for a guest that was refused:\n%s", s)
				}
			}
		})
	}
}

// The clause each refusal in TestAStorageNetworkTheGuardDoesNotAdmitIsRefused says.
const (
	refusedNoAdmit    = `has no rule "` + StorageRuleComment + `" that admits`
	refusedUnmarked   = "does not drop all unmarked storage traffic"
	refusedNetwork    = "admits no storage network covering 10.20.0.0/24"
	refusedNoSet      = "holds no storage network (set storage_v4)"
	refusedNoTable    = "could not read the host role's guest firewall (table inet billet_guard)"
	refusedSetElement = "the host role's storage network could not be read"
	refusedUnhooked   = "of type filter on the"
	refusedFlagged    = "carries flags"
)

// composed is the listing of the guard's table f composes, for a case to change.
func composed(f *fakeNft) string {
	out, err := f.composedGuard()
	if err != nil {
		panic(err)
	}

	return string(out)
}

var guardRefusals = map[string]string{
	"no rule in forward":         refusedNoAdmit,
	"another mark":               refusedNoAdmit,
	"no accept":                  refusedNoAdmit,
	"not the set":                refusedNoAdmit,
	"no guest networks excluded": refusedNoAdmit,
	"an exclusion that misses this guest's network":                        refusedNoAdmit,
	"an exclusion billet cannot read":                                      refusedNoAdmit,
	"the mark compared otherwise":                                          refusedNoAdmit,
	"no unmarked drop":                                                     refusedUnmarked,
	"the unmarked drop after established flows":                            refusedUnmarked,
	"an unmarked rule that does not drop":                                  refusedUnmarked,
	"an unmarked rule that only counts":                                    refusedUnmarked,
	"an unmarked drop of new connections only":                             refusedUnmarked,
	"an unmarked drop on one interface":                                    refusedUnmarked,
	"an unmarked drop of some of the ports":                                refusedUnmarked,
	"an unmarked drop with no port match":                                  refusedUnmarked,
	"an accept before the unmarked drop":                                   refusedUnmarked,
	"a return before the unmarked drop":                                    refusedUnmarked,
	"a statement billet cannot read before the unmarked drop":              refusedUnmarked,
	"an iptables rule before the unmarked drop":                            refusedUnmarked,
	"an unmarked drop excluding the storage network":                       refusedUnmarked,
	"an unmarked drop excluding what the storage rule does not":            refusedUnmarked,
	"a jump before the unmarked drop":                                      refusedUnmarked,
	"an unmarked rule that matches the mark":                               refusedUnmarked,
	"a smaller network":                                                    refusedNetwork,
	"another network":                                                      refusedNetwork,
	"no set":                                                               refusedNoSet,
	"the table unreadable":                                                 refusedNoTable,
	"no table":                                                             refusedNoTable,
	"forward on no hook":                                                   refusedUnhooked,
	"input on the forward hook":                                            refusedUnhooked,
	"a table switched off":                                                 refusedFlagged,
	"an unmarked drop whose exclusions together cover the storage network": refusedUnmarked,
	"an unmarked drop whose exclusions meet across the storage network":    refusedUnmarked,
	"an unmarked drop over a rate":                                         refusedUnmarked,
	"an element billet cannot read":                                        refusedSetElement,
}

// A SET COVERS A NETWORK WITH ONE ELEMENT THAT HOLDS ALL OF IT, in any of the three
// shapes nft lists: an address, a prefix and a range (auto-merge's).
func TestAStorageSetIsReadInEveryShapeNftLists(t *testing.T) {
	t.Parallel()

	var doc nftDocument
	if err := json.Unmarshal([]byte(storageSetOf(`"10.22.0.5",{"prefix":{"addr":"10.20.0.0","len":24}},`+
		`{"range":["10.40.0.0","10.41.255.255"]}`)), &doc); err != nil {
		t.Fatal(err)
	}

	doc.Nftables = append(doc.Nftables, map[string]json.RawMessage{
		"table": json.RawMessage(`{"family":"inet","name":"billet_guard"}`),
	})

	g, err := guardTableStorage(doc)
	if err != nil || !g.found {
		t.Fatalf("the set was not read (found %v): %v", g.found, err)
	}

	held := g.held

	for p, want := range map[string]bool{
		"10.22.0.5/32":   true,
		"10.22.0.4/31":   false,
		"10.20.0.0/24":   true,
		"10.20.0.128/25": true,
		"10.20.0.0/23":   false,
		"10.40.0.0/15":   true,
		"10.40.0.0/14":   false,
	} {
		pr := netip.MustParsePrefix(p)
		if got := slices.ContainsFunc(held, func(iv interval) bool { return iv.covers(pr) }); got != want {
			t.Errorf("%s covered: %v, want %v", p, got, want)
		}
	}
}

// A GUEST WHOSE RULES REFUSE ITS STORAGE NETWORK HAS IT BACK AT THE SWEEP THAT FINDS
// THE GUARD PROVING IT AGAIN, without a restart, and keeps refusing it until then.
func TestAClosedStorageNetworkIsReopenedOnceTheGuardProvesIt(t *testing.T) {
	t.Parallel()

	f := guardAdmitting()
	f.guardForward = regressedForward
	h := preparedHost(t, f)

	if err := h.writeFile(aGuest(), withStorage(t, listed(t, "example.com"), cephNet...), 0xb1e70005); err != nil {
		t.Fatal(err)
	}

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})
	mustCarryNoStorage(t, f, h, "add chain bridge billet_egress job_"+guestKey)

	guest := h.live[guestKey]
	if guest == nil || !guest.storageOff {
		t.Fatal("the restored guest's storage network is not refused")
	}

	// THE RULES ARE THERE, its storage rule among them, SO NOTHING IS PUT BACK: what a
	// sweep owes is the storage alone.
	f.mu.Lock()
	f.tableListing = func(call string) string {
		entries := enforcingEntries(call, guest.mark)
		if strings.Contains(call, "bridge billet_egress") {
			entries = append(entries, `{"rule":{"chain":"job_`+guestKey+`"}}`)
		}

		return `{"nftables":[` + strings.Join(entries, ",") + `]}`
	}
	f.mu.Unlock()

	before := len(f.allScripts())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if got := f.allScripts()[before:]; len(got) != 0 {
		t.Fatalf("a guard that still does not prove it reopened the storage network: %q", got)
	}

	f.mu.Lock()
	f.guardForward = guardForwardOf(unmarkedRule)
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	got := f.allScripts()[before:]
	if len(got) != 1 || !strings.Contains(got[0], "meta mark set 0xb1e80000 accept") ||
		strings.Contains(got[0], "tcp dport { "+StoragePorts+" } counter reject with tcp reset") {
		t.Fatalf("scripts = %q, want the guest's rules marking its storage network again", got)
	}

	if guest.storageOff {
		t.Fatal("the reopened guest is still recorded as refusing its storage network")
	}
}

// A RULE WITH AN EXCLUSION BILLET CANNOT READ (a named set, an IPv6 one) IS AN UNREAD
// MATCH, NOT AN UNREADABLE CHAIN: a drop that carries one, ahead of the unmarked drop,
// leaves a guard that proves the storage network.
func TestAnExclusionBilletCannotReadIsNotAnUnreadableChain(t *testing.T) {
	t.Parallel()

	for name, exclusion := range map[string]string{
		"a named set": `{"match":{"op":"!=","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@other"}}`,
		"an IPv6 set": `{"match":{"op":"!=","left":{"payload":{"protocol":"ip6","field":"daddr"}},` +
			`"right":{"set":[{"prefix":{"addr":"fc00::","len":7}}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := guardAdmitting()
			f.guardForward = guardOf(guardRule0, `{"rule":{"expr":[`+exclusion+`,{"drop":null}]}}`, unmarkedRule,
				establishedRule, storageRule)
			h := preparedHost(t, f)

			if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
				t.Fatalf("a guard with a drop billet reads only in part was refused: %v", err)
			}
		})
	}
}

// THE TWIN: ON A GUARD THAT PROVES IT, A RESTORE AND A REINSTALL PUT A RUNNING GUEST'S
// RULES BACK MARKING ITS STORAGE NETWORK, and record it open.
func TestARunningGuestsRulesGoBackWithStorageOnAGuardThatProvesIt(t *testing.T) {
	t.Parallel()

	mustMark := func(t *testing.T, script string, h *Host) {
		t.Helper()

		if !strings.Contains(script, "meta mark set 0xb1e80000 accept") ||
			strings.Contains(script, "tcp dport { "+StoragePorts+" } counter reject with tcp reset") {
			t.Fatalf("on a guard that proves it, the guest's rules went back without its storage network:\n%s", script)
		}

		if g := h.live[guestKey]; g == nil || g.storageOff {
			t.Fatal("the guest is not on the books with its storage network open")
		}
	}

	t.Run("restore", func(t *testing.T) {
		t.Parallel()

		f := guardAdmitting()
		h := preparedHost(t, f)

		if err := h.writeFile(aGuest(), withStorage(t, listed(t, "example.com"), cephNet...), 0xb1e70005); err != nil {
			t.Fatal(err)
		}

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})
		mustMark(t, scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey), h)
	})

	t.Run("reinstall", func(t *testing.T) {
		t.Parallel()

		f := guardAdmitting()
		h := preparedHost(t, f)

		if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
			t.Fatal(err)
		}

		before := len(f.allScripts())

		f.mu.Lock()
		f.tableListing = func(string) string { return `{"nftables":[]}` }
		f.mu.Unlock()

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		got := f.allScripts()[before:]
		if len(got) != 1 {
			t.Fatalf("scripts = %q, want the guest's rules put back once", got)
		}

		mustMark(t, got[0], h)
	})
}

// THE ROLE'S OPTIONAL DROPS AHEAD OF THE UNMARKED DROP (the SMTP refusal and the three
// rate limits, as nft lists them) let nothing on, so a guard that carries them proves
// the storage network.
func TestTheRolesOptionalDropsAheadOfTheUnmarkedDropAreNoPassage(t *testing.T) {
	t.Parallel()

	guests := `{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"oifname"}},"right":"@guest_ifaces"}}`
	smtp := `{"rule":{"comment":"billet guest smtp","expr":[` + guests + `,` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},"right":25}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	attempts := `{"rule":{"comment":"billet guests' connection attempts","expr":[` + guests + `,` +
		`{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":"new"}},` +
		`{"limit":{"rate":50,"burst":100,"per":"second","inv":true}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	packets := `{"rule":{"comment":"billet guests' packets","expr":[` + guests + `,` +
		`{"limit":{"rate":2000,"burst":2000,"per":"second","inv":true}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	bytes := `{"rule":{"comment":"billet guests' egress","expr":[` + guests + `,` +
		`{"limit":{"rate":1000000,"burst":1000000,"per":"second","rate_unit":"bytes","burst_unit":"bytes","inv":true}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`

	f := guardAdmitting()
	f.guardForward = guardOf(guardRule0, smtp, attempts, packets, bytes, unmarkedRule, establishedRule, storageRule)
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
		t.Fatalf("a guard with the role's optional drops was refused: %v", err)
	}
}

// workspaceDrop is the guard's drop for every workspace's veth, and forwardAccept its
// accept of established flows, each as nft 1.0.9 lists them in a listing of the table
// (measured 2026-11-30); guardTableOf is that listing holding entries, in order.
const (
	workspaceDrop = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","comment":"` +
		WorkspaceStorageUnmarkedComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"bw-*"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},"right":2984771584}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	forwardAccept = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","expr":[` +
		`{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":["established","related"]}},{"accept":null}]}}`
	guardStorageSet = `{"set":{"family":"inet","name":"storage_v4","table":"billet_guard","type":"ipv4_addr",` +
		`"flags":["interval"],"elem":[{"prefix":{"addr":"10.20.0.0","len":24}},"198.51.100.7"]}}`
)

const (
	guardTableEntry = `{"table":{"family":"inet","name":"billet_guard","handle":3}}`
	forwardChain    = `{"chain":{"family":"inet","table":"billet_guard","name":"forward","handle":1,"type":"filter",` +
		`"hook":"forward","prio":0,"policy":"accept"}}`
	inputChain = `{"chain":{"family":"inet","table":"billet_guard","name":"input","handle":2,"type":"filter",` +
		`"hook":"input","prio":0,"policy":"accept"}}`
)

func guardTableOf(entries ...string) string {
	return guardListing(guardTableEntry, forwardChain+`,`+inputChain, entries...)
}

// guardListing is a listing of the guard's table with table and chain as its table's and
// its forward chain's entries, and entries after them.
func guardListing(table, chain string, entries ...string) string {
	return `{"nftables":[{"metainfo":{"version":"1.0.9"}},` + table + `,` + chain +
		strings.Join(append([]string{""}, entries...), ",") + `]}`
}

// A WORKSPACE'S STORAGE NETWORK IS PROVED BY THE GUARD'S DROP FOR EVERY VETH, never by
// the bridges' rules, which no veth's /30 is in: a workspace attaches on a guard whose
// bridge chains say nothing of it, where a bridge guest is refused, and is refused
// where the guard's set does not cover its own network.
func TestAWorkspacesStorageIsProvedByTheGuardsDropForEveryVeth(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.guardTable = guardTableOf(guardStorageSet, workspaceDrop, forwardAccept)
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aWorkspace(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
		t.Fatalf("a workspace with a storage network the guard keeps was refused: %v", err)
	}

	if h.live[guestKey].storageOff {
		t.Error("a workspace's storage network was attached closed")
	}

	if err := h.Attach(t.Context(), Attachment{
		Key: "billet-other", Interface: "bt-9", Network: "billet0", Kind: BridgePort,
	}, withStorage(t, listed(t, "example.com"), cephNet...)); err == nil ||
		!strings.Contains(err.Error(), StorageRuleComment) {
		t.Errorf("a bridge guest on the same guard = %v, want it refused for the guard's rules", err)
	}

	w := aWorkspace()
	w.Key, w.Interface, w.Network = "billet-third", "bw-8", "bw-8"

	if err := h.Attach(t.Context(), w, withStorage(t, listed(t, "example.com"),
		netip.MustParsePrefix("10.99.0.0/24"))); err == nil ||
		!strings.Contains(err.Error(), "admits no storage network covering") {
		t.Errorf("a workspace whose storage network the guard does not hold = %v, want it refused", err)
	}
}

// THE GUARD'S DROP FOR EVERY VETH IS READ WHOLE, from one listing of its table: a table
// that is not there is could-not-tell, never no storage network, since nft answers a
// missing table as it answers a missing set; a table with no set needs no drop; and a
// set is proved only by the whole drop, in forward, ahead of the accept of established
// flows.
func TestTheGuardsDropForEveryVethIsReadWhole(t *testing.T) {
	t.Parallel()

	narrowed := func(insert string) string {
		return strings.Replace(workspaceDrop, `{"counter"`, insert+`,{"counter"`, 1)
	}

	for name, c := range map[string]struct {
		listing string
		storage []netip.Prefix
		want    string // "" is a proof
	}{
		"the whole drop ahead of the accept":  {listing: guardTableOf(guardStorageSet, workspaceDrop, forwardAccept)},
		"no storage network, and none needed": {listing: guardTableOf(forwardAccept)},
		"no storage network for a workspace's own": {
			listing: guardTableOf(forwardAccept), storage: cephNet, want: "holds no storage network",
		},
		"no table": {want: "could not read"},
		"a listing without the table": {
			listing: `{"nftables":[` + guardStorageSet + `,` + workspaceDrop + `]}`, want: "holds no table",
		},
		"no drop": {listing: guardTableOf(guardStorageSet, forwardAccept), want: WorkspaceStorageUnmarkedComment},
		"the drop after the accept": {
			listing: guardTableOf(guardStorageSet, forwardAccept, workspaceDrop), want: WorkspaceStorageUnmarkedComment,
		},
		"the drop in input": {
			listing: guardTableOf(guardStorageSet, strings.Replace(workspaceDrop, `"chain":"forward"`,
				`"chain":"input"`, 1), forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop for the bridges": {
			listing: guardTableOf(guardStorageSet, strings.Replace(workspaceDrop, `"bw-*"`, `"@guest_ifaces"`, 1),
				forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop for one veth": {
			listing: guardTableOf(guardStorageSet, strings.Replace(workspaceDrop, `"bw-*"`, `"bw-1"`, 1),
				forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop narrowed to new connections": {
			listing: guardTableOf(guardStorageSet, narrowed(
				`{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":["new"]}}`), forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop excluding a network": {
			listing: guardTableOf(guardStorageSet, narrowed(`{"match":{"op":"!=","left":{"payload":`+
				`{"protocol":"ip","field":"daddr"}},"right":{"set":[{"prefix":{"addr":"10.20.0.0","len":24}}]}}}`),
				forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop in a chain no hook calls": {
			listing: guardListing(guardTableEntry, `{"chain":{"family":"inet","table":"billet_guard","name":"forward",`+
				`"handle":1}}`, guardStorageSet, workspaceDrop, forwardAccept),
			want: "filters nothing",
		},
		"the drop in a chain on the input hook": {
			listing: guardListing(guardTableEntry, strings.Replace(forwardChain, `"hook":"forward"`, `"hook":"input"`, 1),
				guardStorageSet, workspaceDrop, forwardAccept),
			want: "filters nothing",
		},
		"a table switched off": {
			// AS nft 1.0.9 LISTS A DORMANT TABLE: its own name in flags (measured 2026-11-30).
			listing: guardListing(`{"table":{"family":"inet","name":"billet_guard","handle":3,"flags":"billet_guard"}}`,
				forwardChain, guardStorageSet, workspaceDrop, forwardAccept),
			want: "carries flags",
		},
		"the drop also matching the mark, after": {
			listing: guardTableOf(guardStorageSet, narrowed(
				`{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":2984771584}}`), forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop also matching the mark, before": {
			listing: guardTableOf(guardStorageSet, strings.Replace(workspaceDrop,
				`{"match":{"op":"!=","left":{"meta":{"key":"mark"}}`,
				`{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":2984771584}},`+
					`{"match":{"op":"!=","left":{"meta":{"key":"mark"}}`, 1), forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop over a rate": {
			listing: guardTableOf(guardStorageSet, narrowed(`{"limit":{"rate":1,"burst":5,"per":"second","inv":true}}`),
				forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the drop under a rate": {
			listing: guardTableOf(guardStorageSet, narrowed(`{"limit":{"rate":1,"burst":5,"per":"second"}}`),
				forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
		"the bridges' drop in its place": {
			listing: guardTableOf(guardStorageSet, strings.Replace(workspaceDrop, WorkspaceStorageUnmarkedComment,
				StorageUnmarkedComment, 1), forwardAccept),
			want: WorkspaceStorageUnmarkedComment,
		},
	} {
		run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Join(args, " ") != "-j list table inet billet_guard" {
				return nil, fmt.Errorf("an unexpected call: %v", args)
			}

			if c.listing == "" {
				return nil, errors.New("Error: No such file or directory")
			}

			return []byte(c.listing), nil
		}

		err := checkWorkspaceStorageGuard(t.Context(), run, c.storage)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: = %v, want a refusal naming %q", name, err, c.want)
		}
	}
}

// THE BRIDGES' DROP IS THE GUARD'S GUEST INTERFACES' ALONE: one whose comment is theirs
// and whose interface is every veth does not prove a bridge guest's storage network.
func TestTheBridgesDropIsTheirInterfacesAlone(t *testing.T) {
	t.Parallel()

	f := guardAdmitting()
	f.guardForward = guardForwardOf(strings.Replace(unmarkedRule, `"@guest_ifaces"`, `"bw-*"`, 1))
	h := preparedHost(t, f)

	err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))
	if err == nil || !strings.Contains(err.Error(), StorageUnmarkedComment) {
		t.Errorf("a bridge guest on a drop matching every veth = %v, want it refused", err)
	}
}

// THE ROLE'S GUARD DROPS EVERY VETH'S UNMARKED STORAGE TRAFFIC as checkWorkspaceStorageGuard
// reads it: the veths workspacenet names, the mark, the ports and the comment, defined once
// and used once, in forward ahead of the accept of established flows, inside the block
// that writes the storage network.
func TestTheRolesGuardDropsEveryVethsUnmarkedStorage(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "ansible_collections", "junioryono", "billet", "roles", "host",
		"templates", "network.nft.j2"))
	if err != nil {
		t.Fatal(err)
	}

	guard := string(raw)

	want := fmt.Sprintf(`'iifname "%s" meta mark != %#x ip daddr @storage_v4 tcp dport { %s } counter drop `+
		`comment "%s"'`, workspaceLinks, StorageMark, StoragePorts, WorkspaceStorageUnmarkedComment)
	if strings.Count(guard, want) != 1 {
		t.Fatalf("the role's guard does not define the veths' drop as %q", want)
	}

	const use = "{{ billet_workspace_storage_unmarked }}"

	forward := strings.Index(guard, "chain forward {")
	at := strings.Index(guard, use)
	established := strings.Index(guard, "ct state established,related accept")
	opens := strings.LastIndex(guard[:max(at, 0)], "{% if billet_storage_v4 | length > 0 %}")
	closes := strings.Index(guard[max(at, 0):], "{% endif %}")

	if strings.Count(guard, use) != 1 || forward < 0 || at < forward || established < at || opens < forward ||
		closes < 0 {
		t.Fatalf("the veths' drop is used at %d; forward at %d, established at %d, its block opened at %d", at,
			forward, established, opens)
	}
}

// THE UNMARKED DROP EXEMPTS PART OF A STORAGE NETWORK ONLY WHERE THAT PART IS ONE OF THE
// NODE'S OWN GUEST NETWORKS, read from its bridges, never because the storage rule
// excludes it too: a /25 of the storage network both rules exclude refuses on a node
// with no bridge there, proves on one whose bridge holds it, refuses where that bridge
// cannot be read, and two bridges that together hold all of it still refuse.
func TestTheUnmarkedDropExemptsOnlyTheNodesOwnGuestNetworks(t *testing.T) {
	t.Parallel()

	sharing := func(extra string) *fakeNft {
		f := guardAdmitting()
		both := `{"prefix":{"addr":"172.31.0.0","len":24}},` + extra
		f.guard = guardOf(guardRule0, strings.Replace(storageRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, both, 1))
		f.guardForward = guardOf(guardRule0,
			strings.Replace(unmarkedRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, both, 1), establishedRule,
			strings.Replace(storageRule, `{"prefix":{"addr":"172.31.0.0","len":24}}`, both, 1))

		return f
	}

	half := `{"prefix":{"addr":"10.20.0.128","len":25}}`
	halves := `{"prefix":{"addr":"10.20.0.0","len":25}},` + half

	for _, c := range []struct {
		name    string
		f       *fakeNft
		bridges map[string]string // a bridge's address, or "" for one that cannot be read
		want    string            // "" is a proof
	}{
		{name: "a shared exclusion no bridge holds", f: sharing(half), want: refusedUnmarked},
		{name: "a shared exclusion a bridge holds", f: sharing(half), bridges: map[string]string{"br1": "10.20.0.129/25"}},
		{
			name: "a bridge that cannot be read", f: sharing(half), bridges: map[string]string{"br1": ""},
			want: "could not read the guest network of bridge br1",
		},
		{
			name: "two bridges that hold all of it", f: sharing(halves),
			bridges: map[string]string{"br1": "10.20.0.1/25", "br2": "10.20.0.129/25"}, want: refusedUnmarked,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			// THROUGH THE OPTION THE NODE IS BUILT WITH, so one that told the host nothing
			// fails here.
			h := NewHost(filepath.Join(t.TempDir(), "egress"), slog.Default(), WithRunner(c.f.run),
				WithExclusionFile(filepath.Join(t.TempDir(), "egress.lock")),
				WithGateway(func(name string) (netip.Prefix, error) {
					addr, ok := c.bridges[name]

					switch {
					case !ok:
						return netip.MustParsePrefix("127.0.0.1/8"), nil
					case addr == "":
						return netip.Prefix{}, errors.New("no such device")
					}

					return netip.MustParsePrefix(addr), nil
				}),
				WithLocalAddresses(func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }),
				WithConnectionForget(func(uint32) error { return nil }),
				WithGuestBridges(slices.Sorted(maps.Keys(c.bridges))...))
			t.Cleanup(h.Close)
			h.Prepare(t.Context())

			if err := h.Ready(); err != nil {
				t.Fatalf("not ready: %v", err)
			}

			err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...))

			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("Attach = %v, want a refusal saying %q", err, c.want)
			}
		})
	}
}

// THE GUARD IS READ IN ONE LISTING OF ITS TABLE AND NOTHING ELSE, so the chains, rules and
// set it is proved by are ones one transaction wrote together, never two generations of
// it read a moment apart.
func TestTheGuardIsProvedFromOneListing(t *testing.T) {
	t.Parallel()

	listing := composed(guardAdmitting())

	var calls []string

	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		calls = append(calls, call)

		if call != "-j list table inet billet_guard" || len(calls) > 1 {
			return nil, fmt.Errorf("a read the proof must not make: %q", call)
		}

		return []byte(listing), nil
	}

	if err := checkStorageGuard(t.Context(), run, BridgePort, cephNet, netip.MustParsePrefix("172.31.0.0/24"),
		nil); err != nil {
		t.Fatalf("a whole guard read in one listing was refused: %v", err)
	}

	if len(calls) != 1 {
		t.Errorf("the proof made %d reads (%q), want one listing of the table", len(calls), calls)
	}
}
