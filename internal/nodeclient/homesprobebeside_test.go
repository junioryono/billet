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

// A PROBE OF THE EFS HOMES RUNS BESIDE THE LOOP (#1184): it makes a tunnel of its own and
// touches no compute, so a destroy in flight never holds it, and it never waits in line.
func TestAHomesProbeIsAnsweredWhileADestroyHoldsTheLoop(t *testing.T) {
	t.Parallel()

	compute := &savingCompute{heldCompute: newHeldCompute()}

	polls := &pollCounter{}
	p, c := harnessBehind(t, 30*time.Second, func(h http.Handler) http.Handler {
		return answerVersion(t, nodeapi.VersionHomesProbe, polls.wrap(h))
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
		res, _, err := p.WorkspaceCommand(t.Context(), node, nodeapi.CommandHomesProbe,
			nodeapi.WorkspaceCommand{HomeProbe: &nodeapi.HomeProbe{}},
			nodeplane.WorkspaceDispatch{MinWire: nodeapi.VersionHomesProbe})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	})

	select {
	case res := <-answered:
		if !res.OK {
			t.Fatalf("the probe answered %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a probe of the EFS homes waited behind a destroy")
	}

	if compute.ranInLine(nodeapi.CommandHomesProbe) {
		t.Error("a probe of the EFS homes ran in line")
	}

	// THE DESTROY ENDS while the test's context is live.
	releaseDestroy()
	compute.commands.Wait()
}
