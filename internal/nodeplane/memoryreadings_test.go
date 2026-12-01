package nodeplane

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A REGISTRATION'S GUARD IS TAKEN ONLY FROM A PAIRING THAT CAN REPORT ITS READINGS:
// below VersionMemoryGuard the node cannot, and a guard it named would sell its host
// nothing for ever.
func TestAGuardIsTakenOnlyFromAPairingThatCanReport(t *testing.T) {
	t.Parallel()

	guard := &nodeapi.MemoryGuard{MinAvailableBytes: int64(16 * config.GiB), MaxFullPressure: 5}
	if got := negotiatedMemoryGuard(guard, nodeapi.VersionMemoryGuard-1); got != (alloc.NodeMemoryGuard{}) {
		t.Fatalf("below the version: %+v, want unguarded", got)
	}
	if got := negotiatedMemoryGuard(guard, nodeapi.VersionMemoryGuard); got.MinAvailable != 16*config.GiB ||
		got.MaxFullPressure != 5 {
		t.Fatalf("at the version: %+v", got)
	}
	if got := negotiatedMemoryGuard(nil, nodeapi.VersionMemoryGuard); got != (alloc.NodeMemoryGuard{}) {
		t.Fatalf("no guard: %+v", got)
	}
}

// A READING IS KEPT FOR THE PROCESS THAT SENT IT, stamped with the plane's clock,
// and answers for no other incarnation; one out of range is refused.
func TestAReadingAnswersOnlyForItsProcess(t *testing.T) {
	t.Parallel()

	p := &Plane{}
	h := &handler{plane: p}
	post := func(incarnation string, body nodeapi.MemoryReportRequest) int {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/host-1/memory",
			bytes.NewReader(raw))
		req.SetPathValue("node", "host-1")
		req.Header.Set(nodeapi.HeaderIncarnation, incarnation)
		rec := httptest.NewRecorder()
		h.nodeMemory(rec, req)

		return rec.Code
	}

	before := time.Now()
	if code := post("inc-1", nodeapi.MemoryReportRequest{
		AvailableBytes: 40 << 30, FullPressure: 0.5, RunningLeases: []string{"l1", "l2"},
	}); code !=
		http.StatusNoContent {
		t.Fatalf("a reading was answered %d", code)
	}
	r, ok := p.MemoryReading("host-1", "inc-1")
	if !ok || r.Available != 40*config.GiB || r.FullPressure != 0.5 || !r.Running["l1"] || !r.Running["l2"] ||
		len(r.Running) != 2 || r.At.Before(before) {
		t.Fatalf("read back %+v, %v", r, ok)
	}
	if _, ok := p.MemoryReading("host-1", "inc-2"); ok {
		t.Fatal("another process's reading answered for this one")
	}

	for _, bad := range []nodeapi.MemoryReportRequest{
		{AvailableBytes: -1}, {FullPressure: -0.1}, {FullPressure: 100.5},
		{RunningLeases: make([]string, nodeapi.MaxRunningLeases+1)},
	} {
		if code := post("inc-1", bad); code != http.StatusBadRequest {
			t.Fatalf("%+v was answered %d, want 400", bad, code)
		}
	}
}
