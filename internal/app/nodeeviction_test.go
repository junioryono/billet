package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/store/ceph"
)

// THE SWEEP RUNS BETWEEN FULL PASSES, every supersededSweepEvery, and the full pass
// at once and every cacheEvictionEvery, one at a time and through the tickers the
// node really runs on.
func TestTheNodeSweepsSupersededGenerationsBetweenFullPasses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		var passes, sweeps, running int

		overlapped := false
		track := func(count *int) func() {
			return func() {
				running++
				if running > 1 {
					overlapped = true
				}
				*count++
				running--
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, track(&passes), track(&sweeps))
		}()

		time.Sleep(cacheEvictionEvery + time.Minute)
		synctest.Wait()

		cancel()
		<-done

		if want := int(cacheEvictionEvery / supersededSweepEvery); sweeps != want {
			t.Errorf("the node swept %d times in %s, want %d", sweeps, cacheEvictionEvery, want)
		}
		if passes != 2 {
			t.Errorf("the node ran %d full passes in %s, want one at once and one at its end", passes,
				cacheEvictionEvery)
		}
		if overlapped {
			t.Error("a sweep and a pass ran at the same time")
		}
	})
}

// THE CEPH STORE IS ONE, so the node's assertion finds the sweep on the store it
// really runs; a store that lost the method would otherwise be swept never.
var _ supersededEvictor = (*ceph.Client)(nil)

// AND IT EVICTS UNDER PRESSURE, for the same reason.
var _ pressureEvictor = (*ceph.Client)(nil)

// A PASS AND A SWEEP NEVER OVERLAP, AND A STOP ENDS THE LOOP AT AN IN-FLIGHT SWEEP:
// a sweep due while the first pass runs waits for it, and once the context ends
// the loop returns as soon as the sweep in hand does, starting nothing more.
func TestTheEvictionLoopSerialisesAndStopsAtAnInFlightSweep(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		releasePass := make(chan struct{})
		sweepEntered := make(chan struct{})

		var passes, sweeps int

		evict := func() {
			passes++
			if passes == 1 {
				<-releasePass
			}
		}
		sweep := func() {
			sweeps++
			if sweeps == 1 {
				close(sweepEntered)
				<-ctx.Done()
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, evict, sweep)
		}()

		// THE FIRST PASS HOLDS PAST TWO SWEEP TICKS, and no sweep enters.
		time.Sleep(2*supersededSweepEvery + time.Minute)
		synctest.Wait()

		if sweeps != 0 {
			t.Fatalf("%d sweep(s) ran while the first pass held", sweeps)
		}

		close(releasePass)
		<-sweepEntered

		// A STOP WHILE THE SWEEP IS IN HAND: the loop returns once it does.
		cancel()
		<-done

		if sweeps != 1 {
			t.Errorf("the loop ran %d sweep(s), want the one in hand and none after the stop", sweeps)
		}
		if passes != 1 {
			t.Errorf("the loop ran %d pass(es), want the first only", passes)
		}
	})
}

// A TICK THAT CAME DUE DURING A SWEEP STARTS NOTHING AFTER A STOP. It is ready
// beside the stop, and select picks between ready cases at random, so the case is
// staged many times: a loop that dispatched the tick unasked would start a second
// sweep in about half of them.
func TestATickPendingAtAStopStartsNoSweep(t *testing.T) {
	t.Parallel()

	for attempt := range 32 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())

			release := make(chan struct{})
			entered := make(chan struct{})

			var passes, sweeps int

			sweep := func() {
				sweeps++
				if sweeps == 1 {
					close(entered)
					<-release
				}
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				runEviction(ctx, func() { passes++ }, sweep)
			}()

			<-entered

			// THE SWEEP SPANS ANOTHER TICK, then the stop comes, then the sweep ends.
			time.Sleep(supersededSweepEvery + time.Minute)
			synctest.Wait()
			cancel()
			close(release)
			<-done

			if sweeps != 1 || passes != 1 {
				t.Fatalf("attempt %d: after the stop the loop ran %d sweep(s) and %d pass(es), want 1 and 1",
					attempt, sweeps, passes)
			}
		})
	}
}

// sweeperStore is a store with the superseded sweep, which answers err and
// records the context it was given.
type sweeperStore struct {
	sweeps int
	err    error
	ctx    context.Context
}

func (s *sweeperStore) Evict(context.Context, time.Duration) error { return nil }

func (s *sweeperStore) EvictSuperseded(ctx context.Context) error {
	s.sweeps++
	s.ctx = ctx

	return s.err
}

// passOnlyStore is a store without one.
type passOnlyStore struct{}

func (passOnlyStore) Evict(context.Context, time.Duration) error { return nil }

// THE SWEEP ASKS A STORE THAT HAS ONE, AND SAYS WHEN IT FAILED; a store without
// one is asked nothing.
func TestTheSweepAsksOnlyAStoreThatHasOne(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	store := &sweeperStore{err: errors.New("ceph: the cache lock was held 31s")}

	given, stop := context.WithCancel(t.Context())
	defer stop()

	sweepSuperseded(given, store, log)

	if store.sweeps != 1 {
		t.Errorf("the store was swept %d times, want once", store.sweeps)
	}

	stop()

	if store.ctx == nil || store.ctx.Err() == nil {
		t.Error("cancelling the sweep's context did not reach the store's, so a stop would not reach it")
	}
	if !strings.Contains(logged.String(), "could not sweep superseded cache generations") ||
		!strings.Contains(logged.String(), "held 31s") {
		t.Errorf("the failure was logged as %q, want it said with its cause", logged.String())
	}

	logged.Reset()
	sweepSuperseded(t.Context(), passOnlyStore{}, log)

	if logged.Len() != 0 {
		t.Errorf("a store without the sweep logged %q", logged.String())
	}
}

// pressureStore is a store with both sweeps, recording their order.
type pressureStore struct {
	order  []string
	report ceph.PressureReport
	err    error
}

func (s *pressureStore) Evict(context.Context, time.Duration) error { return nil }

func (s *pressureStore) EvictSuperseded(context.Context) error {
	s.order = append(s.order, "superseded")

	return nil
}

func (s *pressureStore) EvictUnderPressure(context.Context) (ceph.PressureReport, error) {
	s.order = append(s.order, "pressure")

	return s.report, s.err
}

// EVERY SWEEP ASKS ABOUT PRESSURE, AFTER THE SUPERSEDED GENERATIONS GO, and says
// what it found: a pool past its threshold with the fill and what was evicted, a
// failure with its cause, and nothing for a pool with room.
func TestTheSweepEvictsUnderPressureAfterTheSupersededGo(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		report ceph.PressureReport
		err    error
		want   []string
		quiet  bool
	}{
		"room": {report: ceph.PressureReport{Read: true, Fill: 0.5, Target: 0.75, Ceiling: 0.87, CeilingRead: true,
			Threshold: 0.75}, quiet: true},
		"past nearfull already": {report: ceph.PressureReport{Read: true, Fill: 0.3, Target: 0.75, CeilingRead: true},
			want: []string{"past Ceph's nearfull already", "evicted at any fill", "past its fill threshold"}},
		// A CEILING CEPH'S NEARFULL PUTS BELOW THE TARGET BINDS, and one it could not tell
		// leaves the target alone; each is said (#1524).
		"a lower ceiling": {report: ceph.PressureReport{Fill: 0.5, Target: 0.75, Ceiling: 0.6, CeilingRead: true,
			Threshold: 0.6},
			want: []string{"below its configured target", "target=0.75", "ceiling=0.6"}},
		"no ceiling told": {report: ceph.PressureReport{Fill: 0.5, Target: 0.4, Threshold: 0.4,
			CeilingUnread: errors.New("two device classes")},
			want: []string{"configured target alone", "target=0.4", "two device classes"}},
		"pressed": {report: ceph.PressureReport{Read: true, Fill: 0.88, Threshold: 0.75, Evicted: 31}, want: []string{"past its fill threshold", "fill=0.88", "evicted=31"}},
		// PRESSED WITH NOTHING TO TAKE is said too: a pool past its threshold that
		// pressure cannot relieve is the operator's to look at.
		"pressed, nothing to take": {report: ceph.PressureReport{Read: true, Fill: 0.9, Threshold: 0.75}, want: []string{"past its fill threshold", "evicted=0"}},
		"unread":                   {err: errors.New("ceph: read how full the cache pool is: no monitors"), want: []string{"short of room", "no monitors"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logged bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logged, nil))
			store := &pressureStore{report: tc.report, err: tc.err}

			sweepSuperseded(t.Context(), store, log)

			if strings.Join(store.order, ",") != "superseded,pressure" {
				t.Errorf("the sweep ran %v, want the superseded sweep and then pressure", store.order)
			}
			if tc.quiet && logged.Len() != 0 {
				t.Errorf("a pool with room logged %q", logged.String())
			}
			// A FILL NOBODY READ IS NOT PRESSURE: the failure is said, the
			// threshold is not.
			if tc.err != nil && strings.Contains(logged.String(), "past its fill threshold") {
				t.Errorf("an unread fill was logged as pressure: %q", logged.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(logged.String(), want) {
					t.Errorf("the sweep logged %q, want it to say %q", logged.String(), want)
				}
			}
		})
	}
}
