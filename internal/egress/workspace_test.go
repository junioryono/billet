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

// aWorkspace is a workspace's veth, its gateway and its upstream given rather than read:
// nothing answers DNS on a veth, and its address is the provider's.
func aWorkspace() Attachment {
	return Attachment{
		Key: guestKey, Interface: "bw-7", Network: "bw-7", Kind: Routed,
		Gateway:  netip.MustParsePrefix("127.0.0.1/30"),
		Upstream: netip.MustParseAddrPort("127.0.0.1:5353"),
	}
}

// A WORKSPACE IS ATTACHED WITH THE GATEWAY AND THE UPSTREAM IT WAS GIVEN, never what its
// network reads as: the host's resolver is not on a veth, and the rules are made from the
// gateway given. And both are kept, so the next process serves it the same way.
func TestAWorkspaceIsAttachedWithTheGatewayAndUpstreamItWasGiven(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	a := aWorkspace()

	if err := h.Attach(t.Context(), a, listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	// THE GIVEN /30, NOT THE /8 WithGateway ANSWERS FOR ANY DEVICE.
	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	if !strings.Contains(script, "ip saddr != 127.0.0.0/30 goto deny_"+guestKey) {
		t.Errorf("the rules were not made from the gateway given:\n%s", script)
	}

	if got := h.live[guestKey].fwd.upstream; got != a.Upstream {
		t.Errorf("the resolver asks %s, want the upstream given, %s", got, a.Upstream)
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if file.Schema != recordSchema || recordSchema != 2 {
		t.Errorf("the file is schema %d, want %d (2)", file.Schema, recordSchema)
	}

	kept, err := file.attachment()
	if err != nil {
		t.Fatal(err)
	}

	if kept != a {
		t.Errorf("the file keeps %+v, want %+v", kept, a)
	}
}

// THE NEXT PROCESS SERVES A WORKSPACE THE WAY THE FIRST DID: its resolver asks the upstream
// it was given and its rules are made from the gateway it was given, both read back from
// its file, never from its veth, whose address the provider holds and where no resolver
// answers.
func TestTheNextProcessServesAWorkspaceTheSameWay(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), listed(t, "example.com"))
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || a.fwd == nil {
		t.Fatalf("the workspace was not served again: %+v", a)
	}

	if a.fwd.upstream != aWorkspace().Upstream {
		t.Errorf("the next process's resolver asks %s, want the upstream given, %s", a.fwd.upstream,
			aWorkspace().Upstream)
	}

	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	if !strings.Contains(script, "ip saddr != 127.0.0.0/30 goto deny_"+guestKey) {
		t.Errorf("the next process's rules were not made from the gateway given:\n%s", script)
	}
}

// AN ATTACHMENT THAT GIVES NEITHER READS ITS NETWORK AND ASKS THE HOST'S RESOLVER THERE, as
// every bridge guest does.
func TestABridgeGuestStillAsksTheResolverOnItsGateway(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	if got, want := h.live[guestKey].fwd.upstream, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"),
		upstreamDNSPort); got != want {
		t.Errorf("the resolver asks %s, want the host's on the gateway, %s", got, want)
	}

	// AND ITS FILE IS SCHEMA 1, which a node rolled back to a billet reading only that
	// still serves.
	if file, err := h.readFile(guestKey); err != nil || file.Schema != 1 {
		t.Errorf("a bridge guest's file is schema %d (%v), want 1", file.Schema, err)
	}
}

// A SCHEMA 1 FILE STILL READS, as an attachment with no gateway or upstream of its own,
// which is every guest an earlier billet attached; ONE WHOSE GATEWAY DOES NOT PARSE IS AN
// ERROR, never a workspace silently served by the gateway its network reads as.
func TestAnEarlierFileReadsAndABrokenOneDoesNot(t *testing.T) {
	t.Parallel()

	h := aHost(t, newFakeNft())

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	write := func(body string) {
		t.Helper()

		if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(`{"schema":1,"key":"` + guestKey + `","interface":"bt-7","kind":"bridge-port","network":"billet0",` +
		`"listed":true,"allow":["example.com"],"mark":2984706053}`)

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatalf("a schema 1 file: %v", err)
	}

	if a, err := file.attachment(); err != nil || a != aGuest() {
		t.Errorf("a schema 1 file reads as %+v (%v), want %+v", a, err, aGuest())
	}

	write(`{"schema":3,"key":"` + guestKey + `","interface":"bt-7","kind":"bridge-port","network":"billet0"}`)

	if _, err := h.readFile(guestKey); err == nil || !strings.Contains(err.Error(), "schema 3") {
		t.Errorf("a schema 3 file read as %v, want it refused", err)
	}

	// A SCHEMA 1 FILE NAMING WHAT ONLY SCHEMA 2 HAS is not read as it says.
	for _, field := range []string{`"gateway":"10.77.0.1/30"`, `"upstream":"127.0.0.1:53"`} {
		write(`{"schema":1,"key":"` + guestKey + `","interface":"bw-7","kind":"routed","network":"bw-7",` +
			`"listed":true,` + field + `}`)

		if _, err := h.readFile(guestKey); err == nil || !strings.Contains(err.Error(), "schema 1 and names") {
			t.Errorf("a schema 1 file with %s read as %v, want it refused", field, err)
		}
	}

	for field, value := range map[string]string{"gateway": "not-a-prefix", "upstream": "127.0.0.1"} {
		write(`{"schema":2,"key":"` + guestKey + `","interface":"bw-7","kind":"routed","network":"bw-7",` +
			`"listed":true,"` + field + `":"` + value + `"}`)

		file, err := h.readFile(guestKey)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := file.attachment(); err == nil || !strings.Contains(err.Error(), "names a"+
			map[string]string{"gateway": " gateway", "upstream": "n upstream"}[field]) {
			t.Errorf("a file whose %s is %q read as %v, want it refused", field, value, err)
		}
	}
}

// READINESS DRY-RUNS BOTH KINDS: a workspace's chain hangs off the inet family's hook, a
// bridge guest's off the bridge family's, and a kernel can carry one and not the other.
func TestReadinessDryRunsAWorkspacesRulesToo(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	preparedHost(t, f)

	dry := f.allScripts()
	if len(dry) < 2 || !strings.HasPrefix(dry[0], "-c -f -\n") || !strings.HasPrefix(dry[1], "-c -f -\n") {
		t.Fatalf("scripts = %q, want a dry run of each kind first", dry)
	}

	for i, want := range []string{
		"add chain bridge billet_egress job_readiness0",
		`add element inet billet_egress_routed guests { "readiness1" : jump job_readiness1 }`,
	} {
		if !strings.Contains(dry[i], want) {
			t.Errorf("dry run %d has no %q:\n%s", i, want, dry[i])
		}
	}

	// ON THE ONE MARK NO GUEST IS GIVEN, so a dry run beside a running guest adds no key
	// its map already holds to another verdict, which the kernel would refuse.
	for i, script := range dry[:2] {
		if !strings.Contains(script, fmt.Sprintf("%#x : jump dns_readiness%d", markBase, i)) {
			t.Errorf("dry run %d does not use the unallocated mark %#x:\n%s", i, markBase, script)
		}
	}

	if slices.ContainsFunc(dry[2:], func(s string) bool { return strings.Contains(s, "readiness") }) {
		t.Error("a readiness binding was installed for real")
	}
}

// A GUEST IS PUBLIC ONLY WHILE THIS PROCESS SERVES IT SO (#1469): a full workspace's egress,
// attached here refusing the deny list asked about, is; one refusing another list, an open one,
// one detached, and one never attached here are not, so a browser session's fork an older
// process started open is never taken for one refused what a workspace is.
func TestAGuestIsPublicOnlyWhileServedSo(t *testing.T) {
	t.Parallel()

	deny := []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}

	denied, err := Public().WithDeny(deny)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		policy *Policy
		asked  []netip.Prefix
		want   bool
	}{
		"public":                 {Public(), nil, true},
		"public, its deny list":  {denied, deny, true},
		"public, another list":   {denied, nil, false},
		"public, none asked one": {Public(), deny, false},
		"open":                   {Observe(), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := aHost(t, newFakeNft())
			h.Prepare(t.Context())

			if h.ServesPublic(guestKey, c.asked) {
				t.Fatal("a guest never attached here is public")
			}

			if err := h.Attach(t.Context(), aWorkspace(), c.policy); err != nil {
				t.Fatal(err)
			}

			if got := h.ServesPublic(guestKey, c.asked); got != c.want {
				t.Errorf("a guest attached %s is public %t, want %t", name, got, c.want)
			}

			// A GUEST WHOSE RULES THIS PROCESS LOST IS NOT, whatever policy its entry still holds.
			h.mu.Lock()
			h.live[guestKey].lost = true
			h.mu.Unlock()

			if h.ServesPublic(guestKey, c.asked) {
				t.Error("a guest whose rules were lost is public")
			}

			h.mu.Lock()
			h.live[guestKey].lost = false
			h.mu.Unlock()

			h.Detach(t.Context(), guestKey)

			if h.ServesPublic(guestKey, c.asked) {
				t.Error("a guest detached is public")
			}
		})
	}
}

// A DENY LIST IS ONE LIST HOWEVER IT WAS WRITTEN (#1469): nested networks of one address are
// ordered by their length too, so a browser session's fork is compared to its start by it.
func TestADenyListIsOneListHoweverItWasWritten(t *testing.T) {
	t.Parallel()

	wide, narrow := netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("198.51.100.0/25")

	first, err := Public().WithDeny([]netip.Prefix{wide, narrow})
	if err != nil {
		t.Fatal(err)
	}

	second, err := Public().WithDeny([]netip.Prefix{narrow, wide})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(first.Deny(), second.Deny()) {
		t.Errorf("one deny list written two ways reads %v and %v", first.Deny(), second.Deny())
	}
}
