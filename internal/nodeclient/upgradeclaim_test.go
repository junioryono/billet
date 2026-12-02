package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// claimPlane answers a registration at version and records each claim report.
type claimPlane struct {
	version int

	mu      sync.Mutex
	reports []nodeapi.UpgradeClaimRequest
}

func (p *claimPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/register":
		if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
			Version: p.version, LeaseTTLSeconds: 60, PollSeconds: 30,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case "/v1/nodes/n1/upgrade-claim":
		var report nodeapi.UpgradeClaimRequest
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}
		p.mu.Lock()
		p.reports = append(p.reports, report)
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
	}
}

func (p *claimPlane) sent() []nodeapi.UpgradeClaimRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]nodeapi.UpgradeClaimRequest(nil), p.reports...)
}

// A CLAIM REPORT GOES ONLY TO A PLANE WITH THE ROUTE (#1256), and before a
// registration it is said to be unregistered, never lost silently.
func TestAnUpgradeClaimGoesOnlyToAPlaneWithTheRoute(t *testing.T) {
	t.Parallel()

	held := nodeapi.UpgradeClaimRequest{State: "held", Kind: "host-upgrade", Step: "rolled_back"}

	for version, want := range map[int]int{nodeapi.VersionUpgradeClaim - 1: 0, nodeapi.VersionUpgradeClaim: 1} {
		plane := &claimPlane{version: version}
		srv := httptest.NewServer(plane)
		t.Cleanup(srv.Close)

		c, err := New(Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		if err := c.ReportUpgradeClaim(t.Context(), held); !errors.Is(err, errUnregistered) {
			t.Fatalf("v%d: before registering: %v", version, err)
		}

		if err := c.Register(t.Context(), Registration{}); err != nil {
			t.Fatalf("register: %v", err)
		}

		if err := c.ReportUpgradeClaim(t.Context(), held); err != nil {
			t.Fatalf("v%d: ReportUpgradeClaim: %v", version, err)
		}

		if got := plane.sent(); len(got) != want || (want == 1 && got[0] != held) {
			t.Fatalf("v%d: the plane heard %+v, want %d of %+v", version, got, want, held)
		}
	}
}

// scriptedReporter answers each report with the next of its answers, then nil.
type scriptedReporter struct {
	mu      sync.Mutex
	answers []error
	reports []time.Time
}

func (r *scriptedReporter) ReportUpgradeClaim(context.Context, nodeapi.UpgradeClaimRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reports = append(r.reports, time.Now())

	if len(r.answers) == 0 {
		return nil
	}

	err := r.answers[0]
	r.answers = r.answers[1:]

	return err
}

func (r *scriptedReporter) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]time.Time(nil), r.reports...)
}

// AGAIN SOON ONLY FOR AN ANSWER THAT MAY CHANGE SOON: no answer, or not registered
// yet. A refusal and a superseded process wait the whole interval.
func TestTheLoopReportsAgainSoonOnlyWhenAnAnswerMayChange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		answer error
		wait   time.Duration
	}{
		{"refused", ErrRefused, 30 * time.Second},
		{"superseded", ErrSuperseded, 30 * time.Second},
		{"not registered", errUnregistered, 5 * time.Second},
		{"no answer", errors.New("connection reset"), 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				plane := &scriptedReporter{answers: []error{tc.answer}}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})

				go func() {
					defer close(done)

					reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
						UpgradeClaimEvery: 30 * time.Second,
						ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
							return nodeapi.UpgradeClaimRequest{State: "none"}
						},
					})
				}()

				time.Sleep(31 * time.Second)
				synctest.Wait()
				cancel()
				<-done

				got := plane.times()
				if len(got) < 2 || got[1].Sub(got[0]) != tc.wait {
					t.Fatalf("after %v the next report came %v later (%d reports), want %v", tc.answer,
						func() time.Duration {
							if len(got) < 2 {
								return 0
							}

							return got[1].Sub(got[0])
						}(), len(got), tc.wait)
				}
			})
		})
	}
}

// answeringReporter refuses the first reports as unregistered, then takes them.
type answeringReporter struct {
	mu      sync.Mutex
	refuse  int
	reports []time.Time
}

func (r *answeringReporter) ReportUpgradeClaim(context.Context, nodeapi.UpgradeClaimRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reports = append(r.reports, time.Now())

	if r.refuse > 0 {
		r.refuse--

		return errUnregistered
	}

	return nil
}

func (r *answeringReporter) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]time.Time(nil), r.reports...)
}

// THE LOOP REPORTS AT ONCE, AGAIN EVERY SIXTH OF THE INTERVAL UNTIL A REPORT IS
// TAKEN, AND THEN EVERY INTERVAL, so a registration the plane holds no report for
// gets one soon and a released claim stops refusing within the interval.
func TestTheLoopReportsTheClaimSoonAndThenEveryInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &answeringReporter{refuse: 2}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			defer close(done)

			reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
				UpgradeClaimEvery: 30 * time.Second,
				ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
					return nodeapi.UpgradeClaimRequest{State: "none"}
				},
			})
		}()

		time.Sleep(71 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		var offsets []time.Duration
		for _, at := range plane.times() {
			offsets = append(offsets, at.Sub(start))
		}

		want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 40 * time.Second, 70 * time.Second}
		if len(offsets) != len(want) {
			t.Fatalf("reports at %v, want %v", offsets, want)
		}

		for i := range want {
			if offsets[i] != want[i] {
				t.Fatalf("reports at %v, want %v", offsets, want)
			}
		}
	})
}
