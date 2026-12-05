package nodeclient_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
)

// A BROWSER SESSION'S SIGNED-IN PROBE RUNS BESIDE THE LOOP (#1032): it reads a page in a
// browser already running and runs to its whole bound on a page that never decides, so a
// destroy in flight never holds it, and it never holds what is behind it.
func TestABrowserProbeIsAnsweredWhileADestroyHoldsTheLoop(t *testing.T) {
	t.Parallel()

	compute := &savingCompute{heldCompute: newHeldCompute()}

	polls := &pollCounter{}
	p, c := harnessBehind(t, 30*time.Second, func(h http.Handler) http.Handler {
		return answerVersion(t, nodeapi.VersionBrowserProbe, polls.wrap(h))
	})

	ctx, cancel := context.WithCancel(t.Context())

	opts := nodeclient.LoopOptions{
		VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
		GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment, Log: slog.New(slog.DiscardHandler),
		Backoff: 20 * time.Millisecond, LaunchConcurrency: 4,
	}
	nodeclient.SetInLineHookForTest(&opts, func(kind string) {
		compute.mu.Lock()
		compute.inLine = append(compute.inLine, kind)
		compute.mu.Unlock()
	})

	var wg sync.WaitGroup

	wg.Go(func() {
		if err := nodeclient.Run(ctx, c, compute, opts); err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	t.Cleanup(func() {
		compute.releaseAll()
		compute.commands.Wait()
		cancel()
		wg.Wait()
	})

	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	node := p.Nodes()[0]
	releaseDestroy := compute.holdDestroy(73)

	destroyIn(t, &compute.commands, p, 73)
	waitFor(t, func() bool { return compute.seen("destroy-start 73") })

	answered := make(chan nodeapi.CommandResult, 1)

	compute.commands.Go(func() {
		res, _, err := p.WorkspaceCommand(t.Context(), node, nodeapi.CommandBrowserProbe,
			nodeapi.WorkspaceCommand{Compute: "0123456789abcdef0123456789abcdef", Browser: &nodeapi.BrowserStart{
				Session: "fedcba9876543210fedcba9876543210", Launch: "launch-1",
				Probe: &nodeapi.BrowserProbe{URL: "https://example.com/account", SignedIn: "#account",
					SignedOut: "form#login", Within: 30_000},
			}},
			nodeplane.WorkspaceDispatch{MinWire: nodeapi.VersionBrowserProbe, ProbeBy: time.Now().Add(30 * time.Second)})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	})

	// ANSWERED, whatever it found: this compute runs no browser, and what matters is that
	// the answer came while the destroy still held the loop.
	select {
	case res := <-answered:
		if res.ID == "" && res.Error == "" {
			t.Fatalf("the probe answered nothing: %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a browser probe waited behind a destroy")
	}

	if compute.ranInLine(nodeapi.CommandBrowserProbe) {
		t.Error("a browser probe ran in line")
	}

	// THE DESTROY ENDS while the test's context is live.
	releaseDestroy()
	compute.commands.Wait()
}
