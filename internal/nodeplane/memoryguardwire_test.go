package nodeplane_test

import (
	"log/slog"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// planeReadings asks the plane once it is built, as the control plane's assembly
// does: the allocator is built first.
type planeReadings struct {
	plane atomic.Pointer[nodeplane.Plane]
}

func (r *planeReadings) MemoryReading(node, incarnation string) (alloc.MemoryReading, bool) {
	p := r.plane.Load()
	if p == nil {
		return alloc.MemoryReading{}, false
	}

	return p.MemoryReading(node, incarnation)
}

// THROUGH THE REAL CLIENT, WIRE, PLANE AND ALLOCATOR, a guarded node's purchases
// stop when it reports its host short of memory and resume when it reports room
// (#754): the guard rides the registration into the ledger, the readings reach the
// plane, and the allocator asks the plane.
func TestAGuardedNodesPurchasesFollowItsReadings(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tier := config.Tier{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
	}
	readings := &planeReadings{}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 256, MaxMemory: 2048 * config.GiB}, []config.Tier{tier},
		alloc.WithMemoryReadings(readings))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithRegistrar(a),
		nodeplane.WithTierCatalog([]config.Tier{tier}))
	readings.plane.Store(p)
	srv := httptest.NewServer(nodeplane.Handler(log, p, a, nil))
	t.Cleanup(srv.Close)

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if err := c.Register(t.Context(), nodeclient.Registration{Provider: config.ProviderDocker,
		GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment, VCPU: 64, Memory: 512 * config.GiB,
		MemoryGuard: &nodeapi.MemoryGuard{MinAvailableBytes: int64(16 * config.GiB), MaxFullPressure: 5},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	buy := func(want int) int {
		t.Helper()

		leases, err := a.Escrow(t.Context(), tier.Label, want)
		if err != nil {
			t.Fatalf("Escrow: %v", err)
		}

		return len(leases)
	}

	if got := buy(4); got != 0 {
		t.Fatalf("a guarded node with no reading yet bought %d", got)
	}

	if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: int64(40 * config.GiB), FullPressure: 0.2}); err != nil {
		t.Fatalf("ReportMemory: %v", err)
	}
	if got := buy(10); got != 3 {
		t.Fatalf("with 24 GiB above the reserve bought %d 8 GiB guests, want 3", got)
	}

	if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: int64(20 * config.GiB), FullPressure: 0.2}); err != nil {
		t.Fatalf("ReportMemory: %v", err)
	}
	if got := buy(10); got != 0 {
		t.Fatalf("reporting 20 GiB available, with three bought since, bought %d more", got)
	}

	if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: int64(200 * config.GiB), FullPressure: 9}); err != nil {
		t.Fatalf("ReportMemory: %v", err)
	}
	if got := buy(10); got != 0 {
		t.Fatalf("under memory pressure above the guard bought %d", got)
	}

	// THE THREE IT SOLD ARE NOT NAMED RUNNING, so a reading leaving 24 GiB above the
	// reserve still has them to take: nothing more.
	if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{
		AvailableBytes: int64(40 * config.GiB), FullPressure: 0.1,
	}); err != nil {
		t.Fatalf("ReportMemory: %v", err)
	}
	if got := buy(10); got != 0 {
		t.Fatalf("with three 8 GiB guests not yet named running, the host sold %d", got)
	}

	if err := c.ReportMemory(t.Context(), nodeapi.MemoryReportRequest{AvailableBytes: int64(200 * config.GiB), FullPressure: 0.1}); err != nil {
		t.Fatalf("ReportMemory: %v", err)
	}
	if got := buy(10); got != 10 {
		t.Fatalf("once calm with room, bought %d of 10", got)
	}
}
