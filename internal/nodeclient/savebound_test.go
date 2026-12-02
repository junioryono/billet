package nodeclient_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
)

// savingCompute is a held compute that also runs workspace commands, recording the bound
// each save was run with.
type savingCompute struct {
	*heldCompute

	saveMu sync.Mutex
	saves  []int64
}

func (s *savingCompute) WorkspaceCommand(_ context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
	_ bool,
) nodeapi.CommandResult {
	if kind == nodeapi.CommandBrowserSave && cmd.Browser != nil {
		s.saveMu.Lock()
		s.saves = append(s.saves, cmd.Browser.SaveWithin)
		s.saveMu.Unlock()
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
}

func (s *savingCompute) savedWith() []int64 {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	return append([]int64(nil), s.saves...)
}

// savingHarness is heldHarness running compute, on a plane that settles registrations at
// the contexts' wire.
func savingHarness(t *testing.T, compute *savingCompute) (*nodeplane.Plane, string) {
	t.Helper()

	polls := &pollCounter{}
	p, c := harnessBehind(t, 30*time.Second, func(h http.Handler) http.Handler {
		return answerVersion(t, nodeapi.VersionBrowserContexts, polls.wrap(h))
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

	return p, p.Nodes()[0]
}

// A SAVE'S BOUND RUNS FROM WHEN THE NODE TOOK IT: a save taken behind a destroy in flight
// is run with what is left of its bound once the destroy ends, never all of it again, so
// the stop its plane sends after the bound is not held behind it.
func TestASaveTakenBehindADestroyRunsWithWhatIsLeftOfItsBound(t *testing.T) {
	t.Parallel()

	compute := &savingCompute{heldCompute: newHeldCompute()}

	p, node := savingHarness(t, compute)
	releaseDestroy := compute.holdDestroy(71)

	commands := &compute.commands
	destroyIn(t, commands, p, 71)
	waitFor(t, func() bool { return compute.seen("destroy-start 71") })

	const within = 6000

	save := nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32), Browser: &nodeapi.BrowserStart{
		Session: strings.Repeat("b", 32), Launch: "launch-1", SaveWithin: within}}

	answered := make(chan nodeapi.CommandResult, 1)

	commands.Go(func() {
		res, _, err := p.WorkspaceCommand(t.Context(), node, nodeapi.CommandBrowserSave, save,
			nodeplane.WorkspaceDispatch{})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	})

	// TAKEN, AND WAITING behind the destroy for a quarter of its bound.
	waitFor(t, func() bool { return compute.ranInLine(nodeapi.CommandBrowserSave) })

	const waited = 1500 * time.Millisecond

	time.Sleep(waited)
	releaseDestroy()

	select {
	case res := <-answered:
		if !res.OK {
			t.Fatalf("the save answered %+v", res)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the save behind the destroy never ran")
	}

	got := compute.savedWith()
	// WHAT IS LEFT, at most and to within three seconds a loaded runner may take between the
	// loop's clock and the release: never all of it again, never a moment of it.
	if left := within - waited.Milliseconds(); len(got) != 1 || got[0] > left || got[0] < left-3000 {
		t.Errorf("the save taken behind a destroy ran with %v ms of its %d, want at most %d and at least %d", got,
			within, left, left-3000)
	}
}

// A SAVE WHOSE WHOLE BOUND PASSED BEHIND A DESTROY REACHES ITS RUNTIME SPENT, never with a
// moment of its bound it no longer has.
func TestASaveSpentBehindADestroyReachesItsRuntimeSpent(t *testing.T) {
	t.Parallel()

	compute := &savingCompute{heldCompute: newHeldCompute()}

	p, node := savingHarness(t, compute)
	releaseDestroy := compute.holdDestroy(72)

	commands := &compute.commands
	destroyIn(t, commands, p, 72)
	waitFor(t, func() bool { return compute.seen("destroy-start 72") })

	save := nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32), Browser: &nodeapi.BrowserStart{
		Session: strings.Repeat("b", 32), Launch: "launch-1", SaveWithin: 200}}

	answered := make(chan nodeapi.CommandResult, 1)

	commands.Go(func() {
		res, _, err := p.WorkspaceCommand(t.Context(), node, nodeapi.CommandBrowserSave, save,
			nodeplane.WorkspaceDispatch{})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	})

	waitFor(t, func() bool { return compute.ranInLine(nodeapi.CommandBrowserSave) })
	time.Sleep(500 * time.Millisecond)
	releaseDestroy()

	select {
	case <-answered:
	case <-time.After(30 * time.Second):
		t.Fatal("the save behind the destroy never ran")
	}

	if got := compute.savedWith(); len(got) != 1 || got[0] != -1 {
		t.Errorf("a save whose bound passed behind a destroy ran with %v, want it spent (-1)", got)
	}
}
