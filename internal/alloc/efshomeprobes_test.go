package alloc

import (
	"database/sql"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A NODE'S PROBE IS KEPT WHOLE AND READ BACK AS IT WAS, a newer one replacing it; one
// that would not read back is never written.
func TestANodesEFSHomeProbeIsKeptWhole(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	for _, n := range []string{"node-a", "node-b"} {
		mustRegister(t, a, NodeRegistration{Name: n, Provider: config.ProviderFirecracker, VCPU: 4,
			Memory: 8 * config.GiB, Incarnation: n + "-1"})
	}

	first := EFSHomeProbe{Node: "node-a", Incarnation: "node-a-1", FileSystem: "fs-0123456789abcdef0", Targets: []EFSHomeProbeTarget{
		{Target: netip.MustParseAddr("10.2.0.10"), Outcome: "reached"},
		{Target: netip.MustParseAddr("10.2.1.10"), Outcome: "tls"},
	}}

	if err := a.RecordEFSHomeProbe(t.Context(), first); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}

	other := EFSHomeProbe{Node: "node-b", Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0", Targets: []EFSHomeProbeTarget{
		{Target: netip.MustParseAddr("10.2.0.10"), Outcome: "unreachable"},
	}}

	if err := a.RecordEFSHomeProbe(t.Context(), other); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}

	replaced := first
	replaced.Targets = []EFSHomeProbeTarget{{Target: netip.MustParseAddr("10.2.0.10"), Outcome: "timeout"}}

	if err := a.RecordEFSHomeProbe(t.Context(), replaced); err != nil {
		t.Fatalf("RecordEFSHomeProbe again: %v", err)
	}

	got, err := a.EFSHomeProbes(t.Context())
	if err != nil {
		t.Fatalf("EFSHomeProbes: %v", err)
	}

	if len(got) != 2 || got[0].Node != "node-a" || got[1].Node != "node-b" {
		t.Fatalf("the probes read back are %+v, want node-a's then node-b's", got)
	}

	if !reflect.DeepEqual(got[0].Targets, replaced.Targets) || !reflect.DeepEqual(got[1].Targets, other.Targets) ||
		got[0].FileSystem != replaced.FileSystem {
		t.Errorf("the probes read back are %+v, want %+v and %+v", got, replaced, other)
	}

	if time.Since(got[0].ProbedAt) > time.Minute || got[0].ProbedAt.IsZero() {
		t.Errorf("a probe was recorded at %s, not now", got[0].ProbedAt)
	}

	for name, p := range map[string]EFSHomeProbe{
		"no node":          {Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0", Targets: other.Targets},
		"no process":       {Node: "node-b", FileSystem: "fs-0123456789abcdef0", Targets: other.Targets},
		"another process":  {Node: "node-b", Incarnation: "node-b-0", FileSystem: "fs-0123456789abcdef0", Targets: first.Targets},
		"an unknown node":  {Node: "node-c", Incarnation: "node-c-1", FileSystem: "fs-0123456789abcdef0", Targets: other.Targets},
		"no file system":   {Node: "node-b", Incarnation: "node-b-1", Targets: other.Targets},
		"no target":        {Node: "node-b", Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0"},
		"an ipv6 target":   {Node: "node-b", Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0", Targets: []EFSHomeProbeTarget{{Target: netip.MustParseAddr("fd00::1"), Outcome: "reached"}}},
		"another outcome":  {Node: "node-b", Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0", Targets: []EFSHomeProbeTarget{{Target: netip.MustParseAddr("10.2.0.10"), Outcome: "proved"}}},
		"too many targets": {Node: "node-b", Incarnation: "node-b-1", FileSystem: "fs-0123456789abcdef0", Targets: make([]EFSHomeProbeTarget, maxProbeTargets+1)},
	} {
		if err := a.RecordEFSHomeProbe(t.Context(), p); err == nil {
			t.Errorf("a probe with %s was recorded", name)
		}
	}

	if got, err := a.EFSHomeProbes(t.Context()); err != nil || len(got) != 2 ||
		!reflect.DeepEqual(got[1].Targets, other.Targets) {
		t.Errorf("after the refusals the probes are %+v, %v: a refused one was written", got, err)
	}

	// A NODE THAT REGISTERS AGAIN HAS NO ANSWER until its new process gives one: its
	// predecessor's says nothing about it now.
	mustRegister(t, a, NodeRegistration{Name: "node-a", Provider: config.ProviderFirecracker, VCPU: 4,
		Memory: 8 * config.GiB, Incarnation: "node-a-2"})

	if got, err := a.EFSHomeProbes(t.Context()); err != nil || len(got) != 1 || got[0].Node != "node-b" {
		t.Errorf("after node-a registered again the probes are %+v, %v, want node-b's alone", got, err)
	}
}

// A ROW A LATER BILLET WROTE, WHICH THIS ONE CANNOT READ, IS THAT NODE'S COULD-NOT-TELL,
// never an error that hides every other node's answer, and never one of fewer targets.
func TestAnUnreadableProbeRowIsItsNodesAlone(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	for _, n := range []string{"node-a", "node-b", "node-c"} {
		mustRegister(t, a, NodeRegistration{Name: n, Provider: config.ProviderFirecracker, VCPU: 4,
			Memory: 8 * config.GiB, Incarnation: n + "-1"})
	}

	good := EFSHomeProbe{Node: "node-a", Incarnation: "node-a-1", FileSystem: "fs-0123456789abcdef0",
		Targets: []EFSHomeProbeTarget{{Target: netip.MustParseAddr("10.2.0.10"), Outcome: "reached"}}}

	if err := a.RecordEFSHomeProbe(t.Context(), good); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}

	// node-b'S OUTCOME IS ONE THIS BILLET DOES NOT KNOW, at a time it reads; node-c's TIME
	// DOES NOT READ, beside outcomes it does: each alone is the row's reason.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO efs_home_probes (node, incarnation, file_system_id, `+
			`outcomes, probed_at) VALUES ('node-b', 'node-b-1', 'fs-0123456789abcdef0', '10.2.0.10 refused-credential', '`+
			ts(time.Now())+`'), ('node-c', 'node-c-1', 'fs-0123456789abcdef0', '10.2.0.10 reached', `+
			`'2026-12-02T09:00:00Z')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err := a.EFSHomeProbes(t.Context())
	if err != nil || len(got) != 3 {
		t.Fatalf("the probes are %+v, %v; want every node's", got, err)
	}

	if got[1].Node != "node-b" || !strings.Contains(got[1].Unreadable, "targets") ||
		got[2].Node != "node-c" || !strings.Contains(got[2].Unreadable, "time") ||
		len(got[2].Targets) != 0 || got[2].FileSystem != "" {
		t.Errorf("the unreadable rows read as %+v and %+v, each its node's, for its own reason", got[1], got[2])
	}

	if got[0].Node != "node-a" || got[0].Unreadable != "" || len(got[0].Targets) != 1 {
		t.Errorf("the readable row read as %+v", got[0])
	}

	if got[1].Node != "node-b" || got[1].Unreadable == "" || len(got[1].Targets) != 0 || got[1].FileSystem != "" {
		t.Errorf("the unreadable row read as %+v, want it marked unreadable and nothing else of it", got[1])
	}
}

// A ROW THAT DOES NOT READ BACK IS NO ANSWER: what packProbeTargets would not have written
// is refused, never read as fewer targets.
func TestAProbeColumnThatDoesNotReadBackIsRefused(t *testing.T) {
	t.Parallel()

	for _, packed := range []string{"", "10.2.0.10", "10.2.0.10 proved", "fd00::1 reached", "10.2.0.10 reached;",
		"10.2.0.10  reached"} {
		if _, err := unpackProbeTargets(packed); err == nil {
			t.Errorf("%q was read as a probe's targets", packed)
		}
	}
}
