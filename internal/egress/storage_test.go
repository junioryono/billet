package egress

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var cephNet = []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}

// guardWithStorage is a guard listing that carries both rules this package looks for.
const guardWithStorage = `{"nftables":[{"rule":{"comment":"` + GuardRuleComment + `"}},{"rule":{"comment":"` +
	StorageRuleComment + `"}}]}`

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
}

// THE STORAGE RULE MARKS FOR THE GUARD, AND COMES BEFORE THE HOST'S OWN ADDRESSES ARE
// JUDGED, so a monitor on this host is reached by the mark the guard admits.
func TestAGuestsStorageRuleIsMarkedBeforeTheHostIsJudged(t *testing.T) {
	t.Parallel()

	b := binding{
		key: guestKey, iface: guestTap, kind: BridgePort, gateway: netip.MustParsePrefix("172.20.0.1/24"),
		mark: 0xb1e70007, port: 42751, listed: true, storage: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24"),
			netip.MustParsePrefix("10.21.0.0/24")},
		local: []netip.Addr{netip.MustParseAddr("172.20.0.1"), netip.MustParseAddr("10.20.0.5")},
	}
	s := attachScript(b)

	rule := "ip daddr { 10.20.0.0/24, 10.21.0.0/24 } tcp dport { 3300, 6789, 6800-7568 } meta mark set 0xb1e80000 accept"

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

	f := newFakeNft()
	f.guard = guardWithStorage
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), withStorage(t, listed(t, "example.com"), cephNet...)); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)
	if !strings.Contains(script, "ip daddr { 10.20.0.0/24 } tcp dport { "+StoragePorts+" } meta mark set 0xb1e80000 accept") {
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

	want := fmt.Sprintf(`iifname @guest_ifaces meta mark %#x ip daddr @storage_v4 tcp dport { %s } accept comment "%s"`,
		StorageMark, StoragePorts, StorageRuleComment)
	if !strings.Contains(string(raw), want) {
		t.Fatalf("the role's guard does not carry %q", want)
	}
}

// A RUNNING GUEST WITH A STORAGE NETWORK GETS ITS RULE BACK WHEN A NEW PROCESS ADOPTS
// IT, the way a listed guest gets its list back.
func TestAnAdoptedGuestKeepsItsStorageNetwork(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.guard = guardWithStorage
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
