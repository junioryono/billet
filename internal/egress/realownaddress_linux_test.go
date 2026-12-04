//go:build linux

package egress

import (
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"testing"
)

// A WORKSPACE IS REFUSED ITS NODE'S OWN ADDRESS, IN THE KERNEL (#1437): a workspace whose list
// names 203.0.113.0/24 reaches 203.0.113.7 and 203.0.113.8 until the node's probe answers
// 203.0.113.7, is refused it from that sweep while it still reaches .8, is refused both once the
// probe answers .8, and goes on being refused both through a probe that fails and through the
// node's next process, which reads what was learned before it asks. The list is wider than the
// own address on purpose: nothing but the own address refuses it.
func TestRealEgressRefusesAWorkspaceItsNodesOwnAddress(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetworkWith(t, Routed, false)

	upstream := netip.MustParseAddrPort("127.0.0.1:5353")
	n.upstream.serveOn(t, upstream)

	own := netip.MustParseAddr("203.0.113.7")
	next := netip.MustParseAddr("203.0.113.8")

	// BEYOND THE HOST, routed to as the internet is.
	for _, a := range []netip.Addr{own, next} {
		sh(t, "ip", "-n", n.netNS, "addr", "add", a.String()+"/32", "dev", "lo")
		takeAway("ip", "route", "del", a.String()+"/32")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.3.2")
	}

	inNamespace(t, n.netNS, func() {
		for _, a := range []netip.Addr{own, next} {
			n.listen(a, 443)
		}
	})

	// THE CONTROLS: both answer before there are rules.
	n.mustConnect(own, 443)
	n.mustConnect(next, 443)

	p := newProbeServer(t, says("203.0.113.7\n"))

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "own-addresses.json")

	h := realHost(t, dir)
	h.own = ownAt(t, path, p, slog.Default())

	a := realAttachment(n, Routed)
	a.Upstream = upstream

	policy, err := Compile([]string{"203.0.113.0/24"})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, policy); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// NOTHING LEARNED YET: its list reaches both.
	n.mustConnect(own, 443)
	n.mustConnect(next, 443)

	running := map[string]bool{a.Key: true}

	// THE SWEEP THAT LEARNS IT refuses it, and nothing else.
	h.Reconcile(t.Context(), running)
	n.mustBeRefused(own, 443)
	n.mustConnect(next, 443)

	// A CHANGED ADDRESS IS REFUSED AT THE NEXT SWEEP, the old one with it.
	p.answer(says("203.0.113.8"))
	h.Reconcile(t.Context(), running)
	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	// A PROBE THAT FAILS KEEPS THEM.
	p.answer(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		if _, err := io.WriteString(w, "203.0.113.9"); err != nil {
			panic(err)
		}
	})
	h.Reconcile(t.Context(), running)
	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	// THE NODE'S PROCESS REPLACED, its probe still failing: the next one refuses what was learned.
	h.HandOver(t.Context())
	h.Close()

	successor := realHost(t, dir)
	successor.own = ownAt(t, path, p, slog.Default())
	successor.Reconcile(t.Context(), running)

	if g := successor.live[a.Key]; g == nil || !g.listed {
		t.Fatal("the next process did not take the workspace back as listed")
	}

	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	successor.Detach(t.Context(), a.Key)

	// AND THE RULES WERE THE REASON: gone, both answer again.
	n.mustConnect(own, 443)
	n.mustConnect(next, 443)
}
