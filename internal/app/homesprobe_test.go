package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// probingController is a homes controller whose node speaks the probe's wire, with a
// probe to send.
func probingController(t *testing.T) (*scriptedWire, *fakeHomes, *tokenClock, *alloc.Allocator, func()) {
	t.Helper()

	ctl, wire, homes, clock, a := homesController(t, 30*time.Minute)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomesProbe}
	wire.mu.Unlock()

	homes.mu.Lock()
	homes.probe = &nodeapi.HomeProbe{EFS: &nodeapi.EFSHomeDelivery{
		FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
		AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
		MountTargets:   []string{"10.2.1.10", "10.2.2.10"}, UID: 1000000000, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
		SecretAccessKey: nodeapi.NewCredential("probe-secret-padding"),
		SessionToken:    nodeapi.NewCredential("probe-token-padding"),
		ExpiresAt:       clock.now().Add(time.Hour),
	}}
	homes.mu.Unlock()

	presents(t, a, wire, "inc-1")

	return wire, homes, clock, a, func() { passes(t, ctl, 1) }
}

// presents has the node present a process, to the wire and in the ledger alike, as a
// registration does: only the process the ledger records may record a probe.
func presents(t *testing.T, a *alloc.Allocator, wire *scriptedWire, incarnation string) {
	t.Helper()

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
		Incarnation: incarnation,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire.mu.Lock()
	wire.incarnation = incarnation
	wire.mu.Unlock()
}

// EVERY EFS NODE PROVES ITS TUNNEL AT ITS REGISTRATION AND EVERY TEN MINUTES AFTER: its
// answer is recorded whole, the same process is not asked again sooner, and a new process
// is asked at once.
func TestEveryEFSNodeIsAskedToProveItsTunnel(t *testing.T) {
	t.Parallel()

	wire, _, clock, a, pass := probingController(t)

	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 1 {
		t.Fatalf("the node was probed %d times on its first pass, want once", n)
	}

	got, err := a.EFSHomeProbes(t.Context())
	if err != nil || len(got) != 1 || got[0].Node != ctlNode || len(got[0].Targets) != 2 ||
		got[0].Targets[0].Outcome != nodeapi.ProbeReached || got[0].FileSystem != "fs-0123456789abcdef0" {
		t.Fatalf("the ledger records %+v (%v), want the node's whole answer", got, err)
	}

	clock.advance(9 * time.Minute)
	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 1 {
		t.Errorf("the same process was probed again within ten minutes: %d probes", n)
	}

	clock.advance(2 * time.Minute)
	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 2 {
		t.Errorf("the node was not probed again after ten minutes: %d probes", n)
	}

	presents(t, a, wire, "inc-2")

	// ITS PREDECESSOR'S ANSWER IS NOT ITS OWN.
	if got, err := a.EFSHomeProbes(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("a node registered again has %+v (%v) for its answer, want none until it answers", got, err)
	}

	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 3 {
		t.Errorf("a new process was not probed at once: %d probes", n)
	}

	if got, err := a.EFSHomeProbes(t.Context()); err != nil || len(got) != 1 {
		t.Errorf("the new process's answer was not recorded: %+v, %v", got, err)
	}
}

// AN ANSWER THAT DOES NOT READ IS RECORDED NOWHERE AND ASKED AGAIN A MINUTE LATER: a node
// whose answer is not one outcome for each target keeps whatever it said before, which ages.
func TestAProbeAnswerThatDoesNotReadIsNotRecorded(t *testing.T) {
	t.Parallel()

	wire, _, clock, a, pass := probingController(t)

	wire.mu.Lock()
	wire.probes = []nodeapi.HomeProbeTarget{{Target: "10.2.1.10", Outcome: nodeapi.ProbeReached}}
	wire.mu.Unlock()

	pass()

	if got, err := a.EFSHomeProbes(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("an answer naming one of two targets was recorded: %+v, %v", got, err)
	}

	clock.advance(30 * time.Second)
	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 1 {
		t.Errorf("a refused answer was asked again within its minute: %d probes", n)
	}

	clock.advance(time.Minute)
	pass()

	if n := wire.count(nodeapi.CommandHomesProbe); n != 2 {
		t.Errorf("a refused answer was not asked again after its minute: %d probes", n)
	}
}

// A NODE OLDER THAN THE PROBE'S WIRE, ONE THAT ATTACHES NO EFS HOME, AND A DEPLOYMENT WHOSE
// HOMES MAKE NO PROBE ARE ASKED NOTHING.
func TestANodeThatCannotBeProbedIsAskedNothing(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*scriptedWire, *fakeHomes){
		"an older wire": func(w *scriptedWire, _ *fakeHomes) {
			w.wires = map[string]int{ctlNode: nodeapi.VersionHomesProbe - 1}
		},
		"no EFS home":   func(w *scriptedWire, _ *fakeHomes) { w.homes = []string{config.HomesCephFS} },
		"no probe made": func(_ *scriptedWire, h *fakeHomes) { h.probe = nil },
	} {
		wire, homes, _, _, pass := probingController(t)

		wire.mu.Lock()
		homes.mu.Lock()
		set(wire, homes)
		homes.mu.Unlock()
		wire.mu.Unlock()

		pass()

		if n := wire.count(nodeapi.CommandHomesProbe); n != 0 {
			t.Errorf("%s: the node was probed %d times", name, n)
		}
	}
}
