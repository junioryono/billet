//go:build linux

package egress

import (
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// realOwnAddressProbeEnv names the https probe a real run asks for this host's public address.
const realOwnAddressProbeEnv = "BILLET_REAL_OWN_ADDRESS_PROBE"

// A FULL WORKSPACE IS REFUSED ITS NODE'S REAL PUBLIC ADDRESS (#1437): the node asks a real probe
// from its sandbox, which reaches the internet as a node's bridge does, holds the one public
// address it answered, and a full workspace attached after that sweep is refused it at once, by
// the refusal its rules list. NOTHING HERE PRINTS THE ADDRESS, which on a node at home is its
// owner's: every comparison is in this process, and a failure says what failed without it, nor
// any error that could quote it.
func TestRealEgressRefusesAFullWorkspaceItsNodesRealAddress(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	probe := os.Getenv(realOwnAddressProbeEnv)
	if probe == "" {
		t.Skipf("set %s to an https probe, beside %s, to ask a real probe for this host's address", realOwnAddressProbeEnv,
			realEgressEnv)
	}

	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetworkWith(t, Routed, false)

	upstream := netip.MustParseAddrPort("127.0.0.1:5353")
	n.upstream.serveOn(t, upstream)

	// A LOGGER THAT DROPS EVERYTHING, so not even a debug line carries the address.
	quiet := slog.New(slog.DiscardHandler)

	h := realHost(t, t.TempDir())
	h.own = NewOwnAddresses(filepath.Join(t.TempDir(), "own-addresses.json"), probe, quiet)

	running := map[string]bool{}
	h.Reconcile(t.Context(), running)

	held := h.own.Held()
	if len(held) != 1 {
		t.Fatalf("the node holds %d own addresses after one probe, want 1: the probe answered nothing certain, or "+
			"something else was held", len(held))
	}

	addr := held[0]
	if !addr.Is4() || !h.own.public(addr) {
		t.Fatal("the address the probe answered is not a public IPv4 address")
	}

	a := realAttachment(n, Routed)
	a.Upstream = upstream

	if err := h.Attach(t.Context(), a, Public()); err != nil {
		t.Fatal("Attach refused a full workspace on a node that holds its own address")
	}

	// ITS RULES REFUSE IT, BY NAME: the refusal before its list holds the address as a /32.
	listing, err := h.nft(t.Context(), "", "-j", "list", "chain", "inet", "billet_egress_routed", "job_"+a.Key)
	if err != nil {
		t.Fatal("could not list the workspace's chain")
	}

	if !strings.Contains(string(listing), `"prefix": {"addr": "`+addr.String()+`", "len": 32}`) &&
		!strings.Contains(string(listing), `"prefix":{"addr":"`+addr.String()+`","len":32}`) &&
		!slices.ContainsFunc(strings.Split(string(listing), `"`), func(s string) bool { return s == addr.String() }) {
		t.Fatal("the workspace's chain does not name the node's own address")
	}

	// AND A CONNECTION TO IT IS REFUSED AT ONCE, never reaching the router that would hand it on.
	var dialErr error

	started := time.Now()

	inNamespace(t, n.guestNS, func() {
		var conn net.Conn

		conn, dialErr = (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp4", netip.AddrPortFrom(addr, 443).String())
		if conn != nil {
			_ = conn.Close()
		}
	})

	switch took := time.Since(started); {
	case dialErr == nil:
		t.Fatal("a full workspace connected to its node's own address")
	case !errors.Is(dialErr, unix.ECONNREFUSED):
		t.Fatal("a full workspace's connection to its node's own address failed, but was not refused")
	case took > 500*time.Millisecond:
		t.Fatalf("a full workspace's connection to its node's own address was refused after %s, want at once", took)
	}

	h.Detach(t.Context(), a.Key)
}
