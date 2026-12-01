package alloc

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// guardReadings is a control plane's newest reading per node and incarnation.
type guardReadings struct {
	mu       sync.Mutex
	readings map[string]MemoryReading
}

func (g *guardReadings) set(incarnation string, r MemoryReading) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.readings == nil {
		g.readings = map[string]MemoryReading{}
	}
	g.readings["host-1\x00"+incarnation] = r
}

func (g *guardReadings) MemoryReading(node, incarnation string) (MemoryReading, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	r, ok := g.readings[node+"\x00"+incarnation]

	return r, ok
}

// guardedFleet is an allocator over one Firecracker host whose charges never
// bind: 64 vCPU and 480 GiB, an 8 GiB tier, and the host's guard as given.
func guardedFleet(t *testing.T, guard NodeMemoryGuard) (*Allocator, *guardReadings, *time.Time) {
	t.Helper()

	readings := &guardReadings{}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := newBareAllocator(t, Limits{MaxVCPU: 512, MaxMemory: 4096 * config.GiB},
		[]config.Tier{{
			Label: "big", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		}, {
			Label: "other", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		}, {
			Label: "huge", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 32 * config.GiB, Image: "ubuntu-2404-x64",
		}},
		WithMemoryReadings(readings), WithClock(func() time.Time { return now }))

	if _, err := a.RegisterNode(t.Context(), NodeRegistration{
		Name: "host-1", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 480 * config.GiB,
		Incarnation: "inc-1", MemoryGuard: guard,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, readings, &now
}

func bought(t *testing.T, a *Allocator, want int) int {
	t.Helper()

	return len(buy(t, a, want))
}

func buy(t *testing.T, a *Allocator, want int) []*Lease {
	t.Helper()

	leases, err := a.Escrow(t.Context(), "big", want)
	if err != nil {
		t.Fatalf("Escrow: %v", err)
	}

	return leases
}

var nextRequest atomic.Int64

// launch takes leases into launching on host-1, where a pool runner's lease stays
// through its whole job: their guests are running, so a reading taken past the
// reach of their launch has seen them.
func launch(t *testing.T, a *Allocator, leases []*Lease) {
	t.Helper()

	for _, l := range leases {
		request := nextRequest.Add(1)
		if err := a.Assign(t.Context(), l.ID, l.Epoch, request, request); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if err := a.Bind(t.Context(), l.ID, l.Epoch, "host-1"); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		if err := a.Advance(t.Context(), l.ID, l.Epoch, PhaseLaunching); err != nil {
			t.Fatalf("Advance: %v", err)
		}
	}
}

var guard16 = NodeMemoryGuard{MinAvailable: 16 * config.GiB, MaxFullPressure: 5}

// A GUARDED HOST SELLS ONLY WHAT IT HAS AVAILABLE, LESS WHAT IT MUST KEEP, whatever
// its charges leave: 40 GiB available with 16 kept is three 8 GiB guests on a host
// whose charges would take sixty. And what was bought since the reading counts
// against it, so the next purchase on the same reading gets nothing.
func TestAGuardedHostBuysOnlyWhatItHasAvailable(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, FullPressure: 0.5, At: *now})

	first := buy(t, a, 10)
	if len(first) != 3 {
		t.Fatalf("bought %d with 24 GiB to spare above the reserve, want 3", len(first))
	}
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("bought %d more on the same reading, want none: what was bought since counts", got)
	}

	// A NEW READING TAKEN ONCE THEIR GUESTS RUN starts from what the host then has.
	launch(t, a, first)
	*now = now.Add(memoryReadingReach + time.Second)
	readings.set("inc-1", MemoryReading{Available: 32 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 2 {
		t.Fatalf("bought %d with 16 GiB to spare on a newer reading, want 2", got)
	}
}

// COULD NOT TELL REFUSES: no reading, one from another process of the host, a stale
// one, and one past the pressure each sell a guarded host nothing.
func TestAGuardedHostWithoutAFreshCalmReadingBuysNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		set  func(r *guardReadings, now time.Time)
	}{
		{"no reading", func(*guardReadings, time.Time) {}},
		{"another incarnation's reading", func(r *guardReadings, now time.Time) {
			r.set("inc-0", MemoryReading{Available: 400 * config.GiB, At: now})
		}},
		{"a stale reading", func(r *guardReadings, now time.Time) {
			r.set("inc-1", MemoryReading{Available: 400 * config.GiB,
				At: now.Add(-memoryReadingStale - time.Second)})
		}},
		{"pressure past the guard", func(r *guardReadings, now time.Time) {
			r.set("inc-1", MemoryReading{Available: 400 * config.GiB, FullPressure: 5.01, At: now})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, readings, now := guardedFleet(t, guard16)
			tc.set(readings, *now)
			if got := bought(t, a, 10); got != 0 {
				t.Fatalf("bought %d, want none", got)
			}
		})
	}

	// AT THE PRESSURE ITSELF it still buys: the guard is "above".
	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, FullPressure: 5, At: *now})
	if got := bought(t, a, 2); got != 2 {
		t.Fatalf("at the pressure itself bought %d, want 2", got)
	}
}

// AN UNGUARDED HOST BUYS AS IT ALWAYS DID: its charges alone decide, and no reading
// is asked for.
func TestAnUnguardedHostIsHeldToItsChargesAlone(t *testing.T) {
	t.Parallel()

	a, _, _ := guardedFleet(t, NodeMemoryGuard{})
	if got := bought(t, a, 100); got != 60 {
		t.Fatalf("an unguarded 480 GiB host bought %d 8 GiB guests, want 60", got)
	}
}

// THE CHARGES STILL BIND A GUARDED HOST: a reading of more than the host offers
// sells no more than its charges leave.
func TestAGuardedHostIsStillHeldToItsCharges(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 4096 * config.GiB, At: *now})
	if got := bought(t, a, 100); got != 60 {
		t.Fatalf("bought %d, want the 60 the charges allow", got)
	}
}

// A REFUSAL NAMES THE GUARDED HOST AND THE FIGURE that held it, not only that its
// hosts are full.
func TestARefusalSaysWhatTheMemoryGuardHeld(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	why, err := a.WhyNoRoom(t.Context(), "big")
	if err != nil {
		t.Fatalf("WhyNoRoom: %v", err)
	}
	if got := why.String(); !strings.Contains(got, "host-1: no memory reading from its current process") {
		t.Fatalf("with no reading: %q", got)
	}

	readings.set("inc-1", MemoryReading{Available: 20 * config.GiB, At: *now})
	why, err = a.WhyNoRoom(t.Context(), "big")
	if err != nil {
		t.Fatalf("WhyNoRoom: %v", err)
	}
	want := "host-1: 20GiB available, 16GiB kept, 0B not yet seen by the reading, 4GiB to sell"
	if got := why.String(); !strings.Contains(got, want) {
		t.Fatalf("with a reading short of the shape: %q", got)
	}
}

// A READING THAT ARRIVES JUST AFTER A PURCHASE STILL COUNTS IT: the node may have
// measured before the guests it was sold had touched any memory, so what was bought
// in the reach before the reading's receipt is taken off it too.
func TestAReadingJustAfterAPurchaseStillCountsIt(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	first := buy(t, a, 10)
	if len(first) != 3 {
		t.Fatalf("bought %d, want 3", len(first))
	}
	launch(t, a, first)

	*now = now.Add(2 * time.Second)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("a reading 2 s after three purchases, still showing their memory free, sold %d more", got)
	}

	// PAST THE LAUNCH'S REACH, the reading is trusted to have seen them.
	*now = now.Add(memoryReadingReach + time.Second)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("a reading past the reach sold %d, want 3", got)
	}
}

// A PURCHASE NOT LAUNCHED YET COUNTS AGAINST EVERY READING, however old it is: its
// guest has touched nothing, so no reading can have seen it.
func TestAPurchaseNotLaunchedCountsAgainstEveryReading(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("bought %d, want 3", got)
	}

	*now = now.Add(time.Hour)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("a reading an hour later, with three purchases still unlaunched, sold %d more", got)
	}
}

// THE ADMISSION MODEL DOES NOT HOLD A WAITER FOR A HOST THE GUARD WILL NEVER LET
// BUY ITS SHAPE: an empty guarded host with 4 GiB to sell above its reserve could
// never hold an 8 GiB guest, and one with no reading could hold nothing.
func TestTheAdmissionModelBoundsAGuardedHostByItsReading(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}
	if view["big"].CanGrow {
		t.Fatalf("with no reading the tier could grow: %+v", view["big"])
	}

	readings.set("inc-1", MemoryReading{Available: 20 * config.GiB, At: *now})
	if view, err = a.AdmissionView(t.Context()); err != nil || view["big"].CanGrow {
		t.Fatalf("with 4 GiB to sell the tier could grow: %+v, %v", view["big"], err)
	}

	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if view, err = a.AdmissionView(t.Context()); err != nil || !view["big"].CanGrow {
		t.Fatalf("with 24 GiB to sell the tier could not grow: %+v, %v", view["big"], err)
	}
}

// A GUARDED HOST WHOSE READING STOPPED COULD HOLD NOTHING in the admission model,
// whatever its work is charged: could-not-tell, not "what its work frees".
func TestAGuardedHostWhoseReadingStoppedCouldHoldNothing(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	// ANOTHER TIER'S WORK, so what it frees would be room "big" does not hold now.
	others, err := a.Escrow(t.Context(), "other", 3)
	if err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	*now = now.Add(memoryReadingStale + time.Second)
	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}
	if view["big"].CanGrow {
		t.Fatalf("a host whose reading stopped, with 24 GiB of work charged, could grow: %+v", view["big"])
	}
}

// A PURCHASE LAUNCHED JUST BEFORE A READING COUNTS AGAINST IT, however long ago it
// was bought: its guest had touched nothing when the node measured.
func TestAPurchaseLaunchedJustBeforeAReadingCountsAgainstIt(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	first := buy(t, a, 3)

	*now = now.Add(time.Minute)
	launch(t, a, first)
	*now = now.Add(time.Second)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("a reading a second after three launches, still showing their memory free, sold %d", got)
	}
}

// THE ADMISSION MODEL COUNTS UNLAUNCHED WORK ONCE: its memory is still in the
// reading's available and is taken before it is freed, so 40 GiB available, 16 kept
// and 24 unlaunched could hold 24 GiB once the work ends, never the 32 a waiter needs.
func TestTheAdmissionModelCountsUnlaunchedWorkOnce(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if others, err := a.Escrow(t.Context(), "other", 3); err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}

	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}
	if view["huge"].CanGrow {
		t.Fatalf("a 32 GiB tier could grow on a host that will have 24 GiB: %+v", view["huge"])
	}
	if !view["big"].CanGrow {
		t.Fatalf("an 8 GiB tier could not grow on a host that will have 24 GiB: %+v", view["big"])
	}
}

// A RESERVE DEFICIT IS NOT FORGIVEN: 8 GiB available under a 16 GiB reserve, with 8
// GiB of running work, could hold nothing once that work ends; it only restores the
// reserve.
func TestTheAdmissionModelKeepsAReserveDeficit(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	others, err := a.Escrow(t.Context(), "other", 1)
	if err != nil || len(others) != 1 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	*now = now.Add(memoryReadingReach + time.Second)
	readings.set("inc-1", MemoryReading{Available: 8 * config.GiB, At: *now})
	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}
	if view["big"].CanGrow {
		t.Fatalf("a host 8 GiB short of its reserve, with 8 GiB of work, could grow: %+v", view["big"])
	}
}

// A LAUNCHED LEASE IS NOT UNSEEN FOR AS LONG AS IT STAYS IN LAUNCHING: a pool
// runner's lease does through its whole job, and a reading taken past the reach of
// its launch has seen it, so what it frees when it ends counts in the admission
// model. Three running 8 GiB jobs, 16 GiB available and 16 kept still let an 8 GiB
// waiter in line.
func TestARunningPoolJobIsSeenWhileItsLeaseIsLaunching(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	others, err := a.Escrow(t.Context(), "other", 3)
	if err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	*now = now.Add(memoryReadingReach + time.Second)
	readings.set("inc-1", MemoryReading{Available: 16 * config.GiB, At: *now})
	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}
	if !view["big"].CanGrow {
		t.Fatalf("with 24 GiB of running work to free, an 8 GiB tier could not grow: %+v", view["big"])
	}
}

// A LAUNCH STILL IN PROGRESS COUNTS FOR AS LONG AS THE NODE SAYS SO, however long ago
// it began: the lease said launching before the node registered its runner and asked
// the provider, and only the node knows when the guest came back.
func TestALaunchInProgressCountsForAsLongAsTheNodeSaysSo(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	launch(t, a, buy(t, a, 3))

	*now = now.Add(time.Hour)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, Launching: 24 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("an hour into three launches the node still calls in progress, sold %d", got)
	}

	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("once the node says they are done and its reading has them, sold %d, want 3", got)
	}
}

// A WORKSPACE COMPUTE COUNTS UNTIL IT RUNS: its launching is stamped before its start
// is even sent, and it has a phase of its own for running, so however long it has been
// launching, a reading cannot have seen it.
func TestAWorkspaceComputeCountsUntilItRuns(t *testing.T) {
	t.Parallel()

	readings := &guardReadings{}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 1, 4*config.GiB)},
		WithMemoryReadings(readings), WithClock(func() time.Time { return now }))

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspacesWireVersion, WorkspacesWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.Incarnation, reg.MemoryGuard = "inc-1", NodeMemoryGuard{MinAvailable: 4 * config.GiB, MaxFullPressure: 5}
	nodeEpoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	readings.mu.Lock()
	readings.readings = map[string]MemoryReading{wsHost + "\x00inc-1": {Available: 16 * config.GiB, At: now}}
	readings.mu.Unlock()
	g := publishedGolden(t, a, nodeEpoch)
	_, c := createWorkspace(t, a, g, "ws-guarded")
	launched, err := a.MarkComputeLaunching(t.Context(), c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	// THREE MINUTES LAUNCHING, and still not running: counted.
	now = now.Add(3 * time.Minute)
	readings.mu.Lock()
	readings.readings[wsHost+"\x00inc-1"] = MemoryReading{Available: 12 * config.GiB, At: now}
	readings.mu.Unlock()
	if got := len(buyWs(t, a, 5)); got != 1 {
		t.Fatalf("with 12 GiB available, 4 kept and a 4 GiB workspace still launching, sold %d, want 1", got)
	}

	// RUNNING, but the reading taken a second after it turned: still counted.
	if _, err := a.MarkComputeRunning(t.Context(), c.ID, launched); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}
	now = now.Add(time.Second)
	readings.mu.Lock()
	readings.readings[wsHost+"\x00inc-1"] = MemoryReading{Available: 12 * config.GiB, At: now}
	readings.mu.Unlock()
	if got := len(buyWs(t, a, 5)); got != 0 {
		t.Fatalf("a reading a second after the workspace ran, with it and the earlier lease still unseen, sold %d", got)
	}
}

func buyWs(t *testing.T, a *Allocator, want int) []*Lease {
	t.Helper()

	leases, err := a.Escrow(t.Context(), "small", want)
	if err != nil {
		t.Fatalf("Escrow: %v", err)
	}

	return leases
}
