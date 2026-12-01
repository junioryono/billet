package alloc

import (
	"strings"
	"sync"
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

	leases, err := a.Escrow(t.Context(), "big", want)
	if err != nil {
		t.Fatalf("Escrow: %v", err)
	}

	return len(leases)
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

	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("bought %d with 24 GiB to spare above the reserve, want 3", got)
	}
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("bought %d more on the same reading, want none: what was bought since counts", got)
	}

	// A NEW READING THAT SEES THEM starts from what the host then has.
	*now = now.Add(time.Minute)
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
	want := "host-1: 20GiB available, 16GiB kept, 0B bought since the reading, 4GiB to sell"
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
	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("bought %d, want 3", got)
	}

	*now = now.Add(2 * time.Second)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("a reading 2 s after three purchases, still showing their memory free, sold %d more", got)
	}

	// PAST THE REACH, the reading is trusted to have seen them.
	*now = now.Add(memoryReadingReach + time.Second)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if got := bought(t, a, 10); got != 3 {
		t.Fatalf("a reading past the reach sold %d, want 3", got)
	}
}
