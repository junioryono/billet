package app

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	ctlNode       = "ws-node"
	ctlStore      = "ceph:fsid/cache"
	ctlDeployment = "this-deployment"
)

// scriptedWire is the node wire as the controller sees it, answering every command
// the way a node that runs workspaces would and recording what it was asked.
type scriptedWire struct {
	epoch int64
	disks []nodeapi.GoldenDisk
	// unattempted answers every start as one nothing acted on.
	unattempted bool

	mu    sync.Mutex
	asked []nodeapi.Command
}

func (w *scriptedWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	if name != ctlNode {
		return nodeplane.WorkspaceTarget{}, false
	}

	return nodeplane.WorkspaceTarget{Node: ctlNode, Incarnation: "inc-1", LedgerEpoch: w.epoch,
		Wire: nodeapi.VersionWorkspaces, Provider: config.ProviderFirecracker}, true
}

func (w *scriptedWire) WorkspaceCommand(_ context.Context, _ string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, _ nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	w.asked = append(w.asked, nodeapi.Command{Kind: kind, Workspace: &body})
	w.mu.Unlock()

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}

	if w.unattempted && (kind == nodeapi.CommandGoldenBuild || kind == nodeapi.CommandWorkspaceLaunch ||
		kind == nodeapi.CommandWorkspaceResume || kind == nodeapi.CommandWorkspaceFork) {
		return nodeapi.CommandResult{Error: "no node process took the command",
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}, "", nil
	}

	switch kind {
	case nodeapi.CommandGoldenDisks:
		res.Workspace.Disks = w.disks
	case nodeapi.CommandGoldenReclaim:
		res.Workspace.Reclaimed = body.Builders
	case nodeapi.CommandNodeFingerprint:
		res.Workspace.Fingerprint = "sha256:fp"
	case nodeapi.CommandWorkspaceDestroy:
		res.Workspace.Stopped = true
	}

	return res, "inc-1", nil
}

func (w *scriptedWire) kinds() []nodeapi.CommandKind {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []nodeapi.CommandKind
	for idx := range w.asked {
		c := &w.asked[idx]
		out = append(out, c.Kind)
	}

	return out
}

func (w *scriptedWire) reclaimed() [][]string {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out [][]string

	for idx := range w.asked {
		c := &w.asked[idx]
		if c.Kind == nodeapi.CommandGoldenReclaim {
			out = append(out, c.Workspace.Builders)
		}
	}

	return out
}

// controllerOver is the controller over a fresh ledger with one host that runs
// workspaces, as Schedule builds it, and the wire it asks.
func controllerOver(t *testing.T, disks []nodeapi.GoldenDisk) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: nodeapi.VersionWorkspaces, WireVersion: nodeapi.VersionWorkspaces,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire := &scriptedWire{epoch: epoch, disks: disks}

	ctl, err := workspacectl.New(a, wire, &config.WorkspacesConfig{GoldenImages: []string{"img"}},
		ctlDeployment, nil, workspacectl.WithInterval(time.Hour, time.Nanosecond))
	if err != nil {
		t.Fatalf("workspacectl.New: %v", err)
	}

	return ctl, a, wire
}

// THE RECLAIM SWEEP REMOVES ONLY WHAT THIS DEPLOYMENT OWNS AND ITS LEDGER NAMES NO
// BUILDER OF: a family another deployment owns, or whose owner cannot be read, is
// left alone, and so is one a golden in the ledger still names.
func TestTheReclaimSweepRemovesOnlyFamiliesNothingHereNames(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerOver(t, nil)

	named, _, err := a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/web", Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	orphan := strings.Repeat("b", 32)
	foreign := strings.Repeat("c", 32)
	unreadable := strings.Repeat("d", 32)

	wire.disks = []nodeapi.GoldenDisk{
		{Builder: named.BuilderCompute, Deployment: ctlDeployment},
		{Builder: orphan, Deployment: ctlDeployment},
		{Builder: foreign, Deployment: "another-deployment"},
		{Builder: unreadable, Deployment: ""},
	}

	// THE BUILD THIS PASS STARTS FAILS ITS CAPTURE here, which is not this test's
	// subject; what the sweep asks is.
	if err := ctl.Pass(t.Context()); err != nil {
		t.Logf("the pass reported, as the scripted capture answers no evidence: %v", err)
	}

	got := wire.reclaimed()
	if len(got) != 1 || !slices.Equal(got[0], []string{orphan}) {
		t.Fatalf("the sweep reclaimed %v, want exactly [[%s]]: a family a golden names, another "+
			"deployment's and one whose owner cannot be read are never removed", got, orphan)
	}
}

// NOTHING IS STOPPED WITHOUT A REQUEST: a running workspace passed over many times is
// never asked to stop or suspend.
func TestTheControllerStopsNothingItWasNotAskedTo(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	ctl, a, wire := controllerOver(t, nil)

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	// THE CONTROLLER PUBLISHES IT, FINGERPRINTS THE HOST, AND STARTS A WORKSPACE.
	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Fatalf("a pass failed: %v", err)
		}
	}

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "steady", GoldenID: g.ID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Fatalf("a pass failed: %v", err)
		}
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s (%v) after three passes, want running", got.State, err)
	}

	before := len(wire.kinds())

	for range 10 {
		if err := ctl.Pass(ctx); err != nil {
			t.Fatalf("a pass over a running workspace failed: %v", err)
		}
	}

	for _, k := range wire.kinds()[before:] {
		if k == nodeapi.CommandWorkspaceDestroy || k == nodeapi.CommandWorkspaceSuspend {
			t.Fatalf("with no request recorded the controller asked a node to %s", k)
		}
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Fatalf("ten passes with no request left the workspace %s (%v)", got.State, err)
	}
}

// A START NOTHING ACTED ON GOES BACK TO PLACED ONLY ON ITS FIRST ATTEMPT. A build whose
// first launch answer was lost may be running; a retry that never reached a node
// leaves it launching with the process it was handed, so a destroy cannot release it
// unasked and a replacement cannot vouch for it.
func TestAnUnattemptedRetryKeepsAPossiblyStartedCompute(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t, nil)
	wire.unattempted = true

	_, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	// THE FIRST ATTEMPT, never acted on: back to placed.
	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	placed, err := a.WorkspaceCompute(ctx, b.ID)
	if err != nil || placed.Phase != workspace.PhasePlaced {
		t.Fatalf("a first attempt nothing acted on left the builder %s (%v), want placed", placed.Phase, err)
	}

	// AN ATTEMPT WHOSE ANSWER WAS LOST, as the ledger records one handed to inc-1.
	if _, err := a.MarkComputeLaunching(ctx, b.ID, placed.Epoch, "inc-1"); err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	got, err := a.WorkspaceCompute(ctx, b.ID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.Phase != workspace.PhaseLaunching || got.HolderIncarnation != "inc-1" {
		t.Fatalf("a retry nothing acted on left the builder %s held by %q, want launching held by inc-1",
			got.Phase, got.HolderIncarnation)
	}
}
