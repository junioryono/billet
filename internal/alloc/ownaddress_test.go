package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// WHAT A REGISTRATION SAYS OF ITS OWN ADDRESS IS RECORDED ONLY AT THE WIRE THAT SAYS IT, FROM A
// NODE THAT RUNS WORKSPACES, AND ONLY AS ONE OF ITS THREE WORDS (#1437); anything else is unknown.
func TestARegistrationsOwnAddressIsRecordedOnlyWhereItIsSaid(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		reg    NodeRegistration
		wanted string
	}{
		{"yes at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, "yes"},
		{"no at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "no"}, "no"},
		{"could-not-tell at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion,
			OwnAddress: "could-not-tell"}, "could-not-tell"},
		{"yes below the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion - 1,
			OwnAddress: "yes"}, ""},
		{"yes from a node that runs none", NodeRegistration{WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, ""},
		{"another word", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "maybe"}, ""},
		{"nothing", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion}, ""},
	} {
		if got := recordedOwnAddress(tc.reg); got != tc.wanted {
			t.Errorf("%s: recorded %q, want %q", tc.name, got, tc.wanted)
		}
	}
}

// UNDER require_own_address A WORKSPACE IS CREATED AND RESUMED ONLY ON A HOST THAT SAID IT
// REFUSES ITS OWN ADDRESS (#1437): one that said no, could not tell, or is below the wire that
// says it is placed none, and is placed as before once nothing is required.
func TestAWorkspaceIsPlacedOnlyWhereItsOwnAddressIsRefusedWhenThatIsRequired(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	a.requireOwnAddress = true

	at := func(version int, own string) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = version, version
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces, reg.OwnAddress = true, own

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode at %d saying %q: %v", version, own, err)
		}

		if err := a.RecordNodeFingerprint(ctx, wsHost, e, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}
	}

	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "own", GoldenID: g.ID, CreatedBy: "test",
		Network: workspace.Network{Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressFull},
	}

	for _, refused := range []struct {
		version int
		own     string
	}{
		{OwnAddressWireVersion, OwnAddressNo},
		{OwnAddressWireVersion, OwnAddressCouldNotTell},
		{OwnAddressWireVersion, ""},
		{OwnAddressWireVersion - 1, OwnAddressYes},
	} {
		at(refused.version, refused.own)

		if _, c, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) ||
			!strings.Contains(err.Error(), "require_own_address") {
			t.Fatalf("a workspace on a host at %d saying %q answered %v (placed on %q), want no capacity naming "+
				"the requirement", refused.version, refused.own, err, c.Node)
		}
	}

	// NOTHING REQUIRED, A HOST THAT SAID NO IS PLACED ONE, and the refusal names nothing.
	a.requireOwnAddress = false

	at(OwnAddressWireVersion, OwnAddressNo)

	other := req
	other.Name = "unrequired"

	if _, _, err := a.CreateWorkspace(ctx, other); err != nil {
		t.Fatalf("with nothing required a host that said no answered %v", err)
	}

	a.requireOwnAddress = true

	at(OwnAddressWireVersion, OwnAddressYes)

	ws, c, err := a.CreateWorkspace(ctx, req)
	if err != nil {
		t.Fatalf("a workspace on a host that refuses its own address: %v", err)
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

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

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

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace resume: %v", err)
	}

	// ITS RESUME, ON ITS HOST SAYING IT COULD NOT TELL: refused, its generation left eligible.
	at(OwnAddressWireVersion, OwnAddressCouldNotTell)

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "require_own_address") {
		t.Fatalf("a resume on a host that could not tell answered %v, want no capacity naming the requirement", err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationEligible {
		t.Fatalf("a refused resume left the generation %s, want eligible", got.State)
	}

	at(OwnAddressWireVersion, OwnAddressYes)

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("a resume on a host that refuses its own address: %v", err)
	}
}
