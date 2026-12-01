package nodeclient_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
)

// gatedCompute holds every launch open until release is closed, and records how
// many were open at once and whether a destroy ran while any was.
type gatedCompute struct {
	*fakeCompute

	release chan struct{}

	mu              sync.Mutex
	inflight        int
	most            int
	destroyedDuring bool
}

func newGatedCompute() *gatedCompute {
	return &gatedCompute{fakeCompute: &fakeCompute{}, release: make(chan struct{})}
}

// open lets every held launch finish; safe to call more than once.
func (g *gatedCompute) open() {
	g.mu.Lock()
	defer g.mu.Unlock()

	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

// runGated starts the loop and, registered after it so it runs first, opens the
// gate when the test ends: a failed assertion would otherwise leave a launch held
// and the loop's join waiting on it until the package timeout.
func runGated(t *testing.T, c *nodeclient.Client, compute *gatedCompute, concurrency int) {
	t.Helper()

	runLoopWith(t, c, compute, concurrency)
	t.Cleanup(compute.open)
}

func (g *gatedCompute) Launch(
	ctx context.Context, lease *alloc.Lease, tier *nodeapi.TierSpec, job dispatch.Job,
) error {
	g.mu.Lock()
	g.inflight++
	g.most = max(g.most, g.inflight)
	g.mu.Unlock()

	<-g.release

	g.mu.Lock()
	g.inflight--
	g.mu.Unlock()

	return g.fakeCompute.Launch(ctx, lease, tier, job)
}

func (g *gatedCompute) Destroy(ctx context.Context, requestID int64) error {
	g.mu.Lock()
	if g.inflight > 0 {
		g.destroyedDuring = true
	}
	g.mu.Unlock()

	return g.fakeCompute.Destroy(ctx, requestID)
}

func (g *gatedCompute) peak() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.inflight, g.most
}

// runLoopWith is runLoop with the launch concurrency named.
func runLoopWith(t *testing.T, c *nodeclient.Client, compute nodeclient.Compute, concurrency int) {
	t.Helper()

	runLoopWithOptions(t, c, compute, concurrency, nil)
}

// runLoopWithOptions is runLoopWith with the loop's options changed by set first.
func runLoopWithOptions(t *testing.T, c *nodeclient.Client, compute nodeclient.Compute, concurrency int,
	set func(*nodeclient.LoopOptions),
) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())

	opts := nodeclient.LoopOptions{
		VCPU:              testNodeVCPU,
		Memory:            testNodeMemory,
		Provider:          config.ProviderDocker,
		GuestOS:           []config.GuestOS{config.GuestLinux},
		Deployment:        deployment,
		Log:               slog.New(slog.DiscardHandler),
		Backoff:           20 * time.Millisecond,
		LaunchConcurrency: concurrency,
	}

	if set != nil {
		set(&opts)
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		err := nodeclient.Run(ctx, c, compute, opts)
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
}

func testLease(i int) *alloc.Lease {
	return &alloc.Lease{
		ID: fmt.Sprintf("l%d", i), Tier: "billet-2vcpu", VCPU: 2, Memory: 8 * config.GiB,
		GuestOS: config.GuestLinux, Providers: []config.ProviderKind{config.ProviderDocker}, Epoch: 1,
	}
}

// LAUNCHES OVERLAP, AND A DESTROY WAITS FOR THEM. A node that ran one command at a
// time started one runner every 30 to 65 seconds while 230 jobs waited
// (2026-10-03); letting launches overlap must not let a destroy overtake one.
func TestLaunchesOverlapAndADestroyWaitsForThem(t *testing.T) {
	t.Parallel()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	compute := newGatedCompute()
	runGated(t, c, compute, 4)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	// CLEANUPS RUN LAST FIRST: open the gate, then join the launches, then the loop.
	var launches sync.WaitGroup
	t.Cleanup(launches.Wait)
	t.Cleanup(compute.open)
	for i := range 3 {
		launches.Go(func() {
			if err := p.NewRunner().Launch(t.Context(), testLease(i), dispatch.Job{RequestID: int64(100 + i)}); err != nil {
				t.Errorf("Launch %d: %v", i, err)
			}
		})
	}

	waitFor(t, func() bool {
		inflight, _ := compute.peak()

		return inflight == 3
	})

	destroyed := make(chan error, 1)
	go func() { destroyed <- p.NewRunner().Destroy(t.Context(), 42) }()

	// A DESTROY THAT RETURNS WHILE THE LAUNCHES ARE HELD has overtaken them. Not
	// returning within the window proves less, which is why destroyedDuring below
	// is the assertion that carries the test.
	select {
	case err := <-destroyed:
		t.Fatalf("a destroy finished while launches were in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	compute.open()
	launches.Wait()

	if err := <-destroyed; err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, most := compute.peak(); most != 3 {
		t.Errorf("at most %d launches ran at once, want 3", most)
	}

	compute.mu.Lock()
	during := compute.destroyedDuring
	compute.mu.Unlock()

	if during {
		t.Error("a destroy reached the compute while a launch was in flight")
	}
}

// ONE AT A TIME UNLESS THE PROVIDER SAYS OTHERWISE, which is every provider but
// Firecracker.
func TestLaunchesRunOneAtATimeByDefault(t *testing.T) {
	t.Parallel()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	compute := newGatedCompute()
	runGated(t, c, compute, 1)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	var launches sync.WaitGroup
	t.Cleanup(launches.Wait)
	t.Cleanup(compute.open)
	for i := range 2 {
		launches.Go(func() {
			if err := p.NewRunner().Launch(t.Context(), testLease(i), dispatch.Job{RequestID: int64(200 + i)}); err != nil {
				t.Errorf("Launch %d: %v", i, err)
			}
		})
	}

	waitFor(t, func() bool {
		inflight, _ := compute.peak()

		return inflight == 1
	})

	// Long enough for a second launch to have arrived had the loop taken it.
	time.Sleep(100 * time.Millisecond)

	compute.open()
	launches.Wait()

	if _, most := compute.peak(); most != 1 {
		t.Errorf("%d launches ran at once on a node configured for one", most)
	}
}

// gatedReads holds every log read open until its context ends or release closes.
type gatedReads struct {
	*fakeCompute

	release chan struct{}
	holding chan struct{}
}

func (g *gatedReads) ReadJobLog(ctx context.Context, _ nodeapi.LogReadSpec) (nodeapi.LogReadResult, error) {
	g.holding <- struct{}{}

	select {
	case <-g.release:
		return nodeapi.LogReadResult{Held: true}, nil
	case <-ctx.Done():
		return nodeapi.LogReadResult{}, ctx.Err()
	}
}

// READS DO NOT STOP THE LOOP. With every slot taken the next read is answered at once, and
// says so, and a destroy behind it runs: a search is never worth more than the compute waiting
// on the same poll.
func TestABusyReadIsAnsweredAndTheLoopGoesOn(t *testing.T) {
	t.Parallel()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	compute := &gatedReads{fakeCompute: &fakeCompute{}, release: make(chan struct{}), holding: make(chan struct{}, 16)}
	runLoopWith(t, c, compute, 4)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	node := p.Nodes()[0]

	// CLEANUPS RUN LAST FIRST: a failure above the end of this test lets the reads go, then joins
	// them, and the end of it does both while t.Context is still live.
	var reads sync.WaitGroup
	t.Cleanup(reads.Wait)

	release := sync.OnceFunc(func() { close(compute.release) })
	t.Cleanup(release)

	for range nodeclient.LogReadsAtOnce {
		reads.Go(func() {
			if _, err := p.ReadJobLog(t.Context(), node, nodeapi.LogReadSpec{Lease: "l1"}); err != nil {
				t.Errorf("a held read: %v", err)
			}
		})
		<-compute.holding
	}

	_, err := p.ReadJobLog(t.Context(), node, nodeapi.LogReadSpec{Lease: "l1"})
	if err == nil || !strings.Contains(err.Error(), "as many logs as it may") {
		t.Errorf("a read past the slots answered %v, want busy", err)
	}

	destroyed := make(chan error, 1)
	go func() { destroyed <- p.NewRunner().Destroy(t.Context(), 42) }()

	select {
	case err := <-destroyed:
		if err != nil {
			t.Errorf("Destroy: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a destroy waited behind reads")
	}

	release()
	reads.Wait()
}
