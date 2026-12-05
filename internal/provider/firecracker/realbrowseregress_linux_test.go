//go:build linux

package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
)

// The addresses the session is refused: a public one the deny list names, which otherwise
// answers HTTPS, and one on a public network the sandbox's host is on, where nothing answers.
const (
	refusedDenied = "9.9.9.9"
	refusedLAN    = "192.88.99.2"
	refusedLANNet = "192.88.99.1/24"
	refusedLink   = "billetpub0"
)

// A BROWSER SESSION IS REFUSED WHAT A WORKSPACE IS, IN A REAL GUEST (#1469).
//
// A browser session's egress is a full workspace's: every public destination, its own chain
// refusing the networks its host is on and the operator's deny list before anything else,
// resetting each connection at once and recording it. A host on a public network is made in
// the sandbox (a dummy link on 192.88.99.0/24, which IANA marks globally reachable), and the
// session is started refusing 9.9.9.9, a public address whose https answers itself rather than
// redirecting to a name (1.1.1.1 redirects, which the control below would need DNS to follow,
// and DNS is the session's resolver's, reached through its dispatch). Its Chrome, driven over CDP through the VMM's vsock as
// a node's relay stream reaches it, then fetches from a page of example.com, which loaded, so
// a public destination is reached:
//
//   - 9.9.9.9 and an address on the host's public network are refused, not timed out, and
//     the session's own refusals record both;
//   - with the session's veth taken from the dispatch, 9.9.9.9 answers, so the chain was the reason, and
//     the address on the host's network is still dropped by the host's rules around every
//     workspace, silently, as the second layer: their refused set's counter rises (the set's,
//     every workspace veth's, in a sandbox where only this session runs).
//
// It skips wherever requireRealBrowserHost does, and runs in its sandbox, never beside a
// production node in the host's network namespace (#1257).
func TestRealFirecrackerRefusesABrowserSessionWhatAWorkspaceIs(t *testing.T) {
	env, pool, ok := requireRealBrowserHost(t)
	if !ok {
		return
	}

	// THE HOST'S PUBLIC NETWORK, before anything reads the host's networks.
	sh(t, "ip", "link", "add", refusedLink, "type", "dummy")
	t.Cleanup(func() {
		if err := run("ip", "link", "del", refusedLink); err != nil {
			t.Errorf("remove %s: %v", refusedLink, err)
		}
	})
	sh(t, "ip", "addr", "add", refusedLANNet, "dev", refusedLink)
	sh(t, "ip", "link", "set", refusedLink, "up")

	p, snapshot, evidence := newRealBrowserGolden(t.Context(), t, env, pool, "selftest-refuse-")

	policy, err := egress.Public().WithDeny([]netip.Prefix{netip.MustParsePrefix(refusedDenied + "/32")})
	if err != nil {
		t.Fatal(err)
	}

	s := restoreRealSessionUnder(t.Context(), t, p, env, snapshot, evidence, policy)

	realEngineCall(t.Context(), t, p, s.name, s.session, func(conn net.Conn) error {
		_, err := guestbrowser.StartLearning(t.Context(), conn, guestbrowser.Identity{
			Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
			Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
			Scale: 1,
		}, nil, 0)

		return err
	})

	// A PUBLIC DESTINATION IS REACHED: the page waits for example.com to load.
	pg := s.page(t, p)
	defer pg.close()

	before := egressDenied(t, s.name)

	// HTTPS BOTH, since the page is https and Chrome refuses an http fetch from it as mixed content
	// before any packet leaves.
	for _, to := range []string{"https://" + refusedDenied + "/", "https://" + refusedLAN + "/"} {
		// REFUSED, NOT TIMED OUT: a reset answers the connect, where a drop would leave it to its
		// bound; the session's own record below says it was its chain.
		if outcome, took := pg.fetch(t, to); outcome != "refused" {
			t.Errorf("the session fetched %s: %s after %s, want refused", to, outcome, took)
		}
	}

	if after := egressDenied(t, s.name); after < before+2 {
		t.Errorf("the session's own refusals counted %d, then %d: its chain did not refuse both", before, after)
	}

	recorded := deniedSet(t, s.name)
	for _, want := range []string{refusedDenied + " . tcp . 443", refusedLAN + " . tcp . 443"} {
		if !strings.Contains(recorded, want) {
			t.Errorf("the session's refusals do not record %q:\n%s", want, recorded)
		}
	}

	// THE CHAIN WAS THE REASON: with the session's veth no longer sent to it, the deny list's
	// address answers, and the host's rules around every workspace still refuse its own network,
	// silently, by their own counter (the dummy link answers nothing either way, so the fetch's
	// timeout alone would prove nothing). TAKEN FROM THE DISPATCH, as the workspaces' tests take
	// a guest's list away: an emptied chain sends a packet back to a base chain that admits only
	// what a guest's chain accepted, which reaches nothing (measured on ubuntu-01, 2026-12-05).
	link := guestLinkJumpingTo(t.Context(), t, "job_"+s.name)
	sh(t, "nft", "delete", "element", "inet", "billet_egress_routed", "guests", fmt.Sprintf("{ %q }", link))

	if outcome, took := pg.fetch(t, "https://"+refusedDenied+"/"); outcome != "reached" {
		t.Errorf("with the session's chain emptied, %s was %s after %s, want reached", refusedDenied, outcome, took)
	}

	dropped := internalRangesCounter(t)

	if outcome, took := pg.fetch(t, "https://"+refusedLAN+"/"); outcome != "timeout" {
		t.Errorf("with the session's chain emptied, %s was %s after %s, want no answer", refusedLAN, outcome, took)
	}

	if after := internalRangesCounter(t); after <= dropped {
		t.Errorf("the host's refusal of its own networks counted %d, then %d: it did not drop %s", dropped, after,
			refusedLAN)
	}

	// PUT BACK before the session is ended, so its end is the one a node makes.
	sh(t, "nft", "add", "element", "inet", "billet_egress_routed", "guests",
		fmt.Sprintf("{ %q : jump %s }", link, "job_"+s.name))

	s.destroy(t, p)
}

// guestLinkJumpingTo is the veth the routed egress table sends to chain, failing the test when
// none or more than one is.
func guestLinkJumpingTo(ctx context.Context, t *testing.T, chain string) string {
	t.Helper()

	out, err := exec.CommandContext(ctx, "nft", "-j", "list", "map", "inet", "billet_egress_routed", "guests").Output()
	if err != nil {
		t.Fatalf("list the egress table's map: %v", err)
	}

	var listed struct {
		Nftables []struct {
			Map *struct {
				Elem [][]json.RawMessage `json:"elem"`
			} `json:"map"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatalf("read the egress table's map: %v", err)
	}

	var links []string

	for _, entry := range listed.Nftables {
		if entry.Map == nil {
			continue
		}

		for _, elem := range entry.Map.Elem {
			var key string

			var v struct {
				Jump *struct {
					Target string `json:"target"`
				} `json:"jump"`
			}

			if len(elem) == 2 && json.Unmarshal(elem[0], &key) == nil && json.Unmarshal(elem[1], &v) == nil &&
				v.Jump != nil && v.Jump.Target == chain {
				links = append(links, key)
			}
		}
	}

	if len(links) != 1 {
		t.Fatalf("the egress table sends %v to %s, want one veth", links, chain)
	}

	return links[0]
}

// fetch fetches url from the page, its answer opaque, and says what became of it: reached,
// refused (the fetch failed before its bound) or timeout (eight seconds passed), and how
// long it took by the page's clock.
func (pg *realPage) fetch(t *testing.T, url string) (string, time.Duration) {
	t.Helper()

	var evaluated struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	pg.cdp.call(t, pg.session, "Runtime.evaluate", map[string]any{"expression": fmt.Sprintf(`(async () => {
  const began = performance.now();
  let outcome = "reached";
  try {
    await fetch(%s, {mode: "no-cors", cache: "no-store", signal: AbortSignal.timeout(8000)});
  } catch (e) {
    outcome = e.name === "TimeoutError" ? "timeout" : "refused";
  }
  return outcome + " " + Math.round(performance.now() - began);
})()`, strconv.Quote(url)), "returnByValue": true, "awaitPromise": true}, &evaluated)

	outcome, ms, ok := strings.Cut(evaluated.Result.Value, " ")

	took, err := strconv.Atoi(ms)
	if !ok || err != nil {
		t.Fatalf("the fetch of %s answered %q", url, evaluated.Result.Value)
	}

	return outcome, time.Duration(took) * time.Millisecond
}

// deniedSet is the session's own record of what its chain refused, as nft lists it.
func deniedSet(t *testing.T, key string) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "nft", "list", "set", "inet", "billet_egress_routed", "denied_"+key).Output()
	if err != nil {
		t.Fatalf("list the session's refusals: %v", err)
	}

	return string(out)
}
