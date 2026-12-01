package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// memoryPlane answers a registration at version and records each memory report.
type memoryPlane struct {
	version int

	mu      sync.Mutex
	reports []nodeapi.MemoryReportRequest
}

func (p *memoryPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/register":
		if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
			Version: p.version, LeaseTTLSeconds: 60, PollSeconds: 30,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case "/v1/nodes/n1/memory":
		var report nodeapi.MemoryReportRequest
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

func (p *memoryPlane) sent() []nodeapi.MemoryReportRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]nodeapi.MemoryReportRequest(nil), p.reports...)
}

func memoryClient(t *testing.T, version int) (*Client, *memoryPlane) {
	t.Helper()

	plane := &memoryPlane{version: version}
	srv := httptest.NewServer(plane)
	t.Cleanup(srv.Close)

	c, err := New(Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	return c, plane
}

// A READING GOES ONLY TO A PLANE WITH THE ROUTE, and before a registration it is
// said to be unregistered, never lost silently.
func TestAMemoryReadingGoesOnlyToAPlaneWithTheRoute(t *testing.T) {
	t.Parallel()

	for version, want := range map[int]int{nodeapi.VersionMemoryGuard - 1: 0, nodeapi.VersionMemoryGuard: 1} {
		c, plane := memoryClient(t, version)
		if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: 1 << 30, FullPressure: 0.5}); !errors.Is(err, errUnregistered) {
			t.Fatalf("v%d: before registering: %v", version, err)
		}
		if err := c.Register(t.Context(), Registration{}); err != nil {
			t.Fatalf("register: %v", err)
		}
		if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: 1 << 30, FullPressure: 0.5}); err != nil {
			t.Fatalf("v%d: ReportMemory: %v", version, err)
		}
		if got := plane.sent(); len(got) != want {
			t.Fatalf("v%d: the plane heard %d readings, want %d", version, len(got), want)
		}
	}
}

// recordedReports is a plane that records each reading, in memory.
type recordedReports struct {
	mu      sync.Mutex
	reports []nodeapi.MemoryReportRequest
}

func (r *recordedReports) ReportMemory(_ context.Context, reading nodeapi.MemoryReportRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reports = append(r.reports, reading)

	return nil
}

func (r *recordedReports) sent() []nodeapi.MemoryReportRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]nodeapi.MemoryReportRequest(nil), r.reports...)
}

// THE LOOP SENDS A READING EVERY INTERVAL, and a reading it cannot take is not sent,
// so the plane's goes stale and the host is sold nothing.
func TestTheLoopReportsEachReadingItCanTake(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &recordedReports{}
		var readable atomic.Bool
		readable.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			reportMemory(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
				MemoryEvery: 5 * time.Second,
				ReadMemory: func() (nodeapi.MemoryReportRequest, bool) {
					return nodeapi.MemoryReportRequest{
						AvailableBytes: 8 << 30, FullPressure: 1.5, RunningLeases: []string{"l1"},
					}, readable.Load()
				},
			})
		}()

		time.Sleep(12 * time.Second)
		synctest.Wait()
		if got := len(plane.sent()); got != 3 {
			t.Fatalf("over 12 s at a 5 s interval the plane heard %d readings, want 3", got)
		}

		readable.Store(false)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := len(plane.sent()); got != 3 {
			t.Fatalf("an unreadable host sent readings: %d", got)
		}
		cancel()
		<-done

		if r := plane.sent()[0]; r.AvailableBytes != 8<<30 || r.FullPressure != 1.5 || len(r.RunningLeases) != 1 {
			t.Fatalf("sent %+v", r)
		}
	})
}
