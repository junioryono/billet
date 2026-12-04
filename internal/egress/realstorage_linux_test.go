//go:build linux

package egress

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A GUEST WITH A STORAGE NETWORK REACHES CEPH'S PORTS ON IT THROUGH THE ROLE'S GUARD,
// AND NOTHING ELSE INTERNAL; A GUEST WITHOUT ONE IS DROPPED THERE (#513).
//
// The guard below is the role's (network.nft.j2) in miniature: a drop of every guest
// packet to an internal address in forward, a drop of every guest packet to the host
// in input, and ahead of each the rule that admits StorageMark on Ceph's ports to the
// storage network. Two destinations stand for a cluster: realOutside, behind the
// host, for an OSD on another host (the forward path), and the host's own uplink
// address for a monitor on this host (the input path). Each is listened on at a
// Ceph port and at the port just past the range.
//
// THE MARK CROSSES FROM THE BRIDGE FAMILY'S CHAIN TO THE INET FILTER HOOKS: that is
// what this proves beyond the rendering, as the DNS redirect's mark was proved to
// reach nat on 2026-11-04.
func TestRealEgressReachesTheStorageNetworkOnlyByTheMark(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetwork(t, BridgePort)
	local := n.other

	storage := []netip.Prefix{netip.PrefixFrom(realOutside, 32), netip.PrefixFrom(local, 32)}
	nets := realStorageNets(storage)

	// THE ROLE'S RULE, set and guest-network exclusion included (network.nft.j2), so
	// checkStorageGuard reads here what it reads on a host.
	guestNet := netip.PrefixFrom(n.gateway, 24).Masked()
	script := fmt.Sprintf(`add set inet billet_guard storage_v4 { type ipv4_addr; flags interval; auto-merge; elements = { %[3]s } }
add set inet billet_guard guest_ifaces { type ifname; elements = { %[1]q } }
insert rule inet billet_guard input iifname @guest_ifaces meta mark %#[2]x ip daddr @storage_v4 ip daddr != { %[7]s } tcp dport { %[4]s } accept comment %[5]q
add chain inet billet_guard forward { type filter hook forward priority filter; policy accept; }
add rule inet billet_guard forward iifname @guest_ifaces meta mark != %#[2]x ip daddr @storage_v4 ip daddr != { %[7]s } tcp dport { %[4]s } counter drop comment "billet guest storage unmarked"
add rule inet billet_guard forward ct state established,related accept
add rule inet billet_guard forward iifname @guest_ifaces meta mark %#[2]x ip daddr @storage_v4 ip daddr != { %[7]s } tcp dport { %[4]s } accept comment %[5]q
add rule inet billet_guard forward iifname %[1]q ip daddr %[6]s counter drop
`, n.network, StorageMark, nets, StoragePorts, StorageRuleComment, realOutside, guestNet)

	cmd := exec.CommandContext(t.Context(), "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("add the guard's storage rules: %v: %s", err, out)
	}

	n.listen(local, 3300)
	n.listen(local, 7569)

	inNamespace(t, n.netNS, func() {
		n.listen(realOutside, 6800)
		n.listen(realOutside, 7569)
	})

	h := realHost(t, t.TempDir())
	a := realAttachment(n, BridgePort)

	// THE LIST NAMES realOutside, so what turns its other port away is the guard and not
	// the list.
	list, err := Compile([]string{realOutside.String() + "/32"})
	if err != nil {
		t.Fatal(err)
	}

	withHome, err := list.WithStorage(storage)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, withHome); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	n.mustConnect(realOutside, 6800)
	n.mustConnect(local, 3300)
	n.mustBeDropped(realOutside, 7569)
	n.mustBeDropped(local, 7569)

	h.Detach(t.Context(), a.Key)

	// THE CONTROL: the same list without the network, so the same packets carry no mark.
	if err := h.Attach(t.Context(), a, list); err != nil {
		t.Fatalf("Attach without storage: %v", err)
	}

	n.mustBeDropped(realOutside, 6800)
	n.mustBeDropped(local, 3300)

	h.Detach(t.Context(), a.Key)
}

func realStorageNets(prefixes []netip.Prefix) string {
	out := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		out = append(out, p.String())
	}

	return strings.Join(out, ", ")
}

// mustBeDropped holds a connect to timing out: what the guard does, unlike the guest's
// own chain, which refuses at once.
func (n *realNetwork) mustBeDropped(addr netip.Addr, port uint16) {
	n.t.Helper()

	err := n.connect(addr, port)
	if err == nil {
		n.t.Fatalf("connected to %s:%d", addr, port)
	}

	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		n.t.Fatalf("connect to %s:%d = %v, want it dropped", addr, port, err)
	}
}

// THE ROLE'S OWN GUARD, AS IT RENDERS: checkStorageGuard accepts what network.nft.j2
// writes with every optional rule on (the SMTP refusal and all three rate limits ahead
// of the unmarked drop, two guest networks), so it refuses only what the role would
// not write; and it refuses the same guard without its unmarked drop, read from the
// same kernel. BILLET_TEST_ROLE_GUARD names the rendered file, which is loaded into
// this namespace, BILLET_TEST_ROLE_GUARD_STORAGE its public_network and
// BILLET_TEST_ROLE_GUARD_GUEST one of its guest networks.
func TestRealTheRolesRenderedGuardIsProved(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	path := os.Getenv("BILLET_TEST_ROLE_GUARD")
	if path == "" {
		t.Skip("set BILLET_TEST_ROLE_GUARD to network.nft.j2 rendered with a homes block to run this")
	}

	if _, ok := enterRealHost(t); !ok {
		return
	}

	// THE SANDBOX'S OWN GUARD GOES FIRST: the role's rendering is loaded whole, and its chains
	// would meet the minimal one's.
	takeAway("nft", "delete", "table", "inet", "billet_guard")

	storage := []netip.Prefix{netip.MustParsePrefix(os.Getenv("BILLET_TEST_ROLE_GUARD_STORAGE"))}
	guest := netip.MustParsePrefix(os.Getenv("BILLET_TEST_ROLE_GUARD_GUEST"))

	t.Cleanup(func() {
		takeAway("nft", "delete", "table", "inet", "billet_guard")
		takeAway("nft", "delete", "table", "ip", "billet_nat")
	})

	sh(t, "nft", "-f", path)

	if err := checkStorageGuard(t.Context(), runNft, BridgePort, storage, guest, nil); err != nil {
		t.Fatalf("the role's rendered guard is refused: %v", err)
	}

	listing, err := exec.CommandContext(t.Context(), "nft", "-a", "list", "chain", "inet", "billet_guard",
		"forward").Output()
	if err != nil {
		t.Fatal(err)
	}

	var handle string

	for _, line := range strings.Split(string(listing), "\n") {
		if strings.Contains(line, `comment "`+StorageUnmarkedComment+`"`) {
			fields := strings.Fields(line)
			handle = fields[len(fields)-1]
		}
	}

	if handle == "" {
		t.Fatalf("the rendered forward chain has no unmarked drop:\n%s", listing)
	}

	// THE OPTIONS IT IS RENDERED WITH, ahead of the unmarked drop, which is what this
	// proves the check lets past.
	for _, comment := range []string{"billet guest smtp", "billet guests' connection attempts",
		"billet guests' packets", "billet guests' egress"} {
		if !strings.Contains(string(listing), `comment "`+comment+`"`) {
			t.Fatalf("the rendered guard is not rendered with %q:\n%s", comment, listing)
		}
	}

	// AND A WORKSPACE'S: the drop for every veth, read from the same kernel's listing of
	// the whole table, proves its storage network, and the guard without it does not.
	if err := checkStorageGuard(t.Context(), runNft, Routed, storage, guest, nil); err != nil {
		t.Fatalf("the role's rendered guard is refused for a workspace: %v", err)
	}

	var workspaceHandle string

	for _, line := range strings.Split(string(listing), "\n") {
		if strings.Contains(line, `comment "`+WorkspaceStorageUnmarkedComment+`"`) {
			fields := strings.Fields(line)
			workspaceHandle = fields[len(fields)-1]
		}
	}

	if workspaceHandle == "" {
		t.Fatalf("the rendered forward chain has no drop for the veths:\n%s", listing)
	}

	sh(t, "nft", "delete", "rule", "inet", "billet_guard", "forward", "handle", workspaceHandle)

	if err := checkStorageGuard(t.Context(), runNft, Routed, storage, guest, nil); err == nil ||
		!strings.Contains(err.Error(), WorkspaceStorageUnmarkedComment) {
		t.Fatalf("the rendered guard without its drop for the veths answered %v for a workspace", err)
	}

	sh(t, "nft", "delete", "rule", "inet", "billet_guard", "forward", "handle", handle)

	if err := checkStorageGuard(t.Context(), runNft, BridgePort, storage, guest, nil); err == nil ||
		!strings.Contains(err.Error(), StorageUnmarkedComment) {
		t.Fatalf("the rendered guard without its unmarked drop answered %v", err)
	}

	// A GUARD THAT IS NOT THERE IS COULD-NOT-TELL, never no storage network: nft answers
	// a missing table as it answers a missing set.
	sh(t, "nft", "delete", "table", "inet", "billet_guard")

	if err := checkWorkspaceStorageGuard(t.Context(), runNft, nil); err == nil ||
		!strings.Contains(err.Error(), "could not read") {
		t.Fatalf("no guard table answered %v for a workspace, want could-not-tell", err)
	}
}
