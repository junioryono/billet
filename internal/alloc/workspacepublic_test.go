package alloc

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A FULL WORKSPACE IS HELD TO A HOST AT PublicWireVersion AT EVERY STEP THAT PLACES OR KEEPS
// IT (#1320): its create, the request to suspend it and the suspend itself are refused on a
// host below it, and so is its resume, which leaves its generation eligible; each is taken
// once the host speaks it again.
func TestAFullWorkspaceIsHeldToItsWireAtEveryStep(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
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

	below := fmt.Sprintf("speaks wire %d, below the %d it needs", PublicWireVersion-1, PublicWireVersion)
	full := workspace.Network{Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressFull}
	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "full", GoldenID: g.ID, CreatedBy: "test", Network: full,
	}

	// THE HOST IS AT THE WORKSPACES' WIRE, below the public one: no full workspace is placed, and
	// a limited one is.
	at(PublicWireVersion - 1)

	if _, c, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a full workspace on a host below wire %d answered %v (placed on %q), want no capacity",
			PublicWireVersion, err, c.Node)
	}

	limited := req
	limited.Name, limited.Network = "limited", workspace.Network{Allow: []string{}, PreviewPorts: []uint16{}}

	if _, _, err := a.CreateWorkspace(ctx, limited); err != nil {
		t.Fatalf("a limited workspace on a host below wire %d: %v", PublicWireVersion, err)
	}

	at(PublicWireVersion)

	ws, c, err := a.CreateWorkspace(ctx, req)
	if err != nil {
		t.Fatalf("a full workspace on a host at wire %d: %v", PublicWireVersion, err)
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
	at(PublicWireVersion - 1)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), below) {
		t.Fatalf("a full workspace's suspend asked of a host below wire %d answered %v, want refused", PublicWireVersion,
			err)
	}

	at(PublicWireVersion)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	at(PublicWireVersion - 1)

	ws = wsOf(t, a, ws.ID)
	if _, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), below) {
		t.Fatalf("a full workspace's suspend on a host below wire %d answered %v, want refused", PublicWireVersion, err)
	}

	at(PublicWireVersion)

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
	at(PublicWireVersion - 1)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace resume: %v", err)
	}

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a full workspace's resume on a host below wire %d answered %v, want no capacity",
			PublicWireVersion, err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationEligible {
		t.Fatalf("a refused resume left the generation %s, want eligible", got.State)
	}

	at(PublicWireVersion)

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("a full workspace's resume on a host at wire %d: %v", PublicWireVersion, err)
	}
}
