package alloc

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// EVERY WORKSPACE, WHATEVER ITS LEVEL, IS HELD TO A HOST AT WorkspaceWireVersion AT EVERY STEP
// THAT PLACES OR KEEPS IT (#1320): only a node at it refuses a workspace its host's networks
// and the operator's deny list, and applies a full one's every public destination. Its create,
// the request to suspend it and the suspend itself are refused on a host below it, and so is
// its resume, which leaves its generation eligible; each is taken once the host speaks it
// again.
func TestEveryWorkspaceIsHeldToTheWorkspacesWireAtEveryStep(t *testing.T) {
	for name, network := range map[string]workspace.Network{
		"limited":       {Allow: []string{"a.example.com"}, PreviewPorts: []uint16{}, Level: config.EgressLimited},
		"full":          {Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressFull},
		"before levels": {Allow: []string{}, PreviewPorts: []uint16{}},
	} {
		t.Run(name, func(t *testing.T) { heldToTheWorkspacesWire(t, network) })
	}
}

func heldToTheWorkspacesWire(t *testing.T, network workspace.Network) {
	t.Helper()

	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)

	at := func(version int) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = version, version
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces = true

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode at %d: %v", version, err)
		}

		if err := a.RecordNodeFingerprint(ctx, wsHost, e, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint at %d: %v", version, err)
		}
	}

	below := fmt.Sprintf("speaks wire %d, below the %d it needs", WorkspaceWireVersion-1, WorkspaceWireVersion)
	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "held", GoldenID: g.ID, CreatedBy: "test", Network: network,
	}

	at(WorkspaceWireVersion - 1)

	if _, c, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a workspace on a host below wire %d answered %v (placed on %q), want no capacity",
			WorkspaceWireVersion, err, c.Node)
	}

	at(WorkspaceWireVersion)

	ws, c, err := a.CreateWorkspace(ctx, req)
	if err != nil {
		t.Fatalf("a workspace on a host at wire %d: %v", WorkspaceWireVersion, err)
	}

	e, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.MarkComputeRunning(ctx, c.ID, e); err != nil {
		t.Fatal(err)
	}

	ws = wsOf(t, a, ws.ID)
	if err := a.FinishStart(ctx, ws.ID, ws.Epoch, c.ID); err != nil {
		t.Fatal(err)
	}

	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}

	// THE REQUEST TO SUSPEND IT, AND THE SUSPEND, each on a host below.
	at(WorkspaceWireVersion - 1)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), below) {
		t.Fatalf("a suspend asked of a host below wire %d answered %v, want refused", WorkspaceWireVersion, err)
	}

	at(WorkspaceWireVersion)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	at(WorkspaceWireVersion - 1)

	ws = wsOf(t, a, ws.ID)
	if _, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), below) {
		t.Fatalf("a suspend on a host below wire %d answered %v, want refused", WorkspaceWireVersion, err)
	}

	at(WorkspaceWireVersion)

	ws = wsOf(t, a, ws.ID)

	gen, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	if err := a.CompleteGeneration(ctx, gen.ID, workspace.GenerationEvidence{
		Workspace: ws.ID, Generation: gen.ID, Source: c.ID, Fingerprint: wsFingerprint, Record: "r", State: "s",
		Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	// ITS RESUME, on a host below: refused, its generation left eligible.
	at(WorkspaceWireVersion - 1)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace resume: %v", err)
	}

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a resume on a host below wire %d answered %v, want no capacity", WorkspaceWireVersion, err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationEligible {
		t.Fatalf("a refused resume left the generation %s, want eligible", got.State)
	}

	at(WorkspaceWireVersion)

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("a resume on a host at wire %d: %v", WorkspaceWireVersion, err)
	}
}
