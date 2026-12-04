package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	wsHost        = "ws-host"
	wsStore       = "ceph:test-fsid/cache"
	wsImage       = "golden-image"
	wsDeployment  = "deployment-under-test"
	wsHolder      = "incarnation-one"
	wsFingerprint = "sha256:fingerprint"
)

// newWorkspaceAllocator is an allocator over one Firecracker host that runs
// workspaces and builds goldens, 8 vCPU and 16GiB, under a deployment ceiling of
// the same, with one 2 vCPU tier beside it.
func newWorkspaceAllocator(t *testing.T, opts ...Option) (*Allocator, int64) {
	t.Helper()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, opts...)

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, epoch
}

// publishedGolden builds, captures, records and publishes a golden of acme/test
// through every step the controller takes, and records the host's fingerprint.
func publishedGolden(t *testing.T, a *Allocator, nodeEpoch int64) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, evidenceFor(g, b.ID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, nodeEpoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return got
}

func evidenceFor(g workspace.Golden, builder string) workspace.GoldenEvidence {
	return workspace.GoldenEvidence{
		Deployment: wsDeployment, Builder: builder, Scope: g.Scope, Disk: "golden-" + builder + "@g1",
		Fingerprint: wsFingerprint, Record: "sha256:record", State: "sha256:state", Memory: "sha256:memory",
	}
}

func createWorkspace(t *testing.T, a *Allocator, g workspace.Golden, name string) (workspace.Workspace, workspace.Compute) {
	t.Helper()

	ws, c, err := a.CreateWorkspace(t.Context(), CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test",
		Name: name, GoldenID: g.ID, CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace %s: %v", name, err)
	}

	return ws, c
}

// runningWorkspace creates a workspace and records its compute running and the
// start finished, as the controller does.
func runningWorkspace(t *testing.T, a *Allocator, g workspace.Golden, name string) (workspace.Workspace, workspace.Compute) {
	t.Helper()

	ctx := t.Context()
	ws, c := createWorkspace(t, a, g, name)

	epoch, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err := a.MarkComputeRunning(ctx, c.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	ws, err = a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	if err := a.FinishStart(ctx, ws.ID, ws.Epoch, c.ID); err != nil {
		t.Fatalf("FinishStart: %v", err)
	}

	ws, err = a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	return ws, c
}

// THE STATE MACHINES ARE WRITTEN DOWN, and a terminal state has no successor.
func TestWorkspaceAndComputeStateMachinesEndInTerminalStates(t *testing.T) {
	for _, s := range []workspace.State{workspace.StateDestroyed, workspace.StateFailed} {
		if len(workspaceTransitions[s]) != 0 {
			t.Errorf("terminal workspace state %s has successors %v", s, workspaceTransitions[s])
		}
	}

	for _, p := range []workspace.Phase{workspace.PhaseGone, workspace.PhaseRefused} {
		if len(computeTransitions[p]) != 0 {
			t.Errorf("an ended compute phase %s has successors %v", p, computeTransitions[p])
		}
	}

	for from, tos := range workspaceTransitions {
		if !from.Valid() {
			t.Errorf("the workspace machine names %q, which is not a state", from)
		}

		for _, to := range tos {
			if !to.Valid() {
				t.Errorf("%s may move to %q, which is not a state", from, to)
			}
		}
	}

	// NO SUSPENDED WORKSPACE RUNS AGAIN WITHOUT A RESUME, and none comes back once
	// it needs recovery except by being destroyed.
	if workspaceMayMove(workspace.StateSuspended, workspace.StateRunning) {
		t.Errorf("a suspended workspace may move straight to running")
	}

	if workspaceMayMove(workspace.StateNeedsRecovery, workspace.StateRunning) {
		t.Errorf("a workspace that needs recovery may move straight to running")
	}

	if computeMayMove(workspace.PhaseRunning, workspace.PhaseRefused) {
		t.Errorf("a compute that ran may be released as one that never started")
	}
}

// A WORKSPACE IS CHARGED TO ITS HOST'S ROOM FROM THE MOMENT IT IS CREATED, and a
// tier sees the room it took; the room comes back only on proof.
func TestAWorkspaceIsChargedAgainstTheRoomATierBuysFrom(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	// 8 vCPU / 2 vCPU tier = 4 runners, before any workspace.
	if got := headroom(t, a, "small"); got != 4 {
		t.Fatalf("before a workspace the tier has room for %d, want 4", got)
	}

	_, c := createWorkspace(t, a, g, "one")

	if got := headroom(t, a, "small"); got != 3 {
		t.Fatalf("with a placed workspace the tier has room for %d, want 3: a workspace not counted "+
			"would let a tier sell its room", got)
	}

	if err := a.MarkComputeRefused(t.Context(), c.ID, c.Epoch, "test", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if got := headroom(t, a, "small"); got != 4 {
		t.Fatalf("after a refused start the tier has room for %d, want 4", got)
	}
}

// CONCURRENT CREATES NEVER OVERCOMMIT the host: placement and insert are one
// transaction, as escrow's are.
func TestConcurrentWorkspaceCreatesNeverOvercommit(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	const attempts = 32

	var (
		wg      sync.WaitGroup
		granted atomic.Int32
		other   atomic.Int32
	)

	for i := range attempts {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
				Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test",
				Name: "ws-" + strings.Repeat("a", i+1), GoldenID: g.ID, CreatedBy: "test",
			})

			switch {
			case err == nil:
				granted.Add(1)
			case errors.Is(err, ErrNoCapacity):
			default:
				other.Add(1)
				t.Errorf("unexpected CreateWorkspace error: %v", err)
			}
		}()
	}

	wg.Wait()

	if n := other.Load(); n != 0 {
		t.Fatalf("%d creates failed for unexpected reasons", n)
	}

	// 8 vCPU host, 2 vCPU golden.
	if got := granted.Load(); got != 4 {
		t.Fatalf("granted %d workspaces of 2 vCPU on an 8 vCPU host, want exactly 4", got)
	}
}

// A HOST THAT DOES NOT RUN WORKSPACES, OR WHOSE FINGERPRINT IS NOT THE GOLDEN'S, IS
// PLACED NONE: could-not-tell is not a match.
func TestAWorkspaceIsPlacedOnlyWhereItCanBeRestored(t *testing.T) {
	t.Run("no fingerprint", func(t *testing.T) {
		a, epoch := newWorkspaceAllocator(t)
		g := publishedGolden(t, a, epoch)

		// A REGISTRATION MOVES THE EPOCH, so the fingerprint asked under the last one
		// says nothing now.
		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces = true

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test", Name: "stale", GoldenID: g.ID,
			CreatedBy: "test",
		})
		if !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("a create on a host whose fingerprint was asked under an earlier registration "+
				"answered %v, want ErrNoCapacity", err)
		}
	})

	t.Run("runs none", func(t *testing.T) {
		a, epoch := newWorkspaceAllocator(t)
		g := publishedGolden(t, a, epoch)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		reg.BuildsGoldens, reg.GoldenStore = true, wsStore

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		_, _, err = a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test", Name: "none", GoldenID: g.ID,
			CreatedBy: "test",
		})
		if !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("a create where no host runs workspaces answered %v, want ErrNoCapacity", err)
		}
	})

	// A HOST BELOW THE RESTORE BARRIER'S WIRE, its fingerprint the golden's, is placed
	// none: it would release a fork it never proved unique (#938).
	t.Run("below the restore barrier", func(t *testing.T) {
		a, epoch := newWorkspaceAllocator(t)
		g := publishedGolden(t, a, epoch)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion-1, WorkspaceWireVersion-1
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces = true

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		_, _, err = a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: "older", GoldenID: g.ID, CreatedBy: "test",
		})
		if !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("a create where the only host is below the restore barrier's wire answered %v, want "+
				"ErrNoCapacity", err)
		}
	})

	// A GOLDEN NOT YET SHARED THROUGH ITS STORE is restored only where a copy is: a
	// second host of the same store, fingerprint identical, may take it only once the
	// share is recorded.
	t.Run("unshared", func(t *testing.T) {
		ctx := t.Context()
		a, epoch := newWorkspaceAllocator(t)
		g := publishedGolden(t, a, epoch)

		// THE HOST HOLDING THE COPY NO LONGER RUNS WORKSPACES.
		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		reg.BuildsGoldens, reg.GoldenStore = true, wsStore

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", wsHost, err)
		}

		other := testRegistration("ws-other", config.ProviderFirecracker)
		other.VCPU, other.Memory = 8, 16*config.GiB
		other.WireMax, other.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		other.RunsWorkspaces, other.BuildsGoldens, other.GoldenStore = true, true, wsStore
		other.SuspendsWorkspaces = true

		otherEpoch, err := a.RegisterNode(ctx, other)
		if err != nil {
			t.Fatalf("RegisterNode ws-other: %v", err)
		}

		if err := a.RecordNodeFingerprint(ctx, "ws-other", otherEpoch, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		req := CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test", Name: "elsewhere", GoldenID: g.ID,
			CreatedBy: "test",
		}

		if _, _, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("a create of an unshared golden on a host holding no copy answered %v, want ErrNoCapacity", err)
		}

		if err := a.MarkGoldenShared(ctx, g.ID); err != nil {
			t.Fatalf("MarkGoldenShared: %v", err)
		}

		_, c, err := a.CreateWorkspace(ctx, req)
		if err != nil {
			t.Fatalf("a create of a shared golden answered %v", err)
		}

		if c.Node != "ws-other" {
			t.Fatalf("the shared golden's workspace went to %q, want ws-other", c.Node)
		}
	})
}

// NOTHING IS SUSPENDED, FORKED OR RESUMED ON A HOST THAT DID NOT SAY IT SUSPENDS (#1070):
// a suspend request, a fork and a generation are refused before anything is recorded,
// so nothing is left that a destroy cannot discard, and a resume is placed nowhere.
func TestNothingIsSuspendedForkedOrResumedOnAHostThatCannot(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "plain")

	// THE SUSPEND IS RECORDED WHILE THE HOST SAID IT SUSPENDS, then the host registers
	// again saying it does not.
	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore

	next, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, next, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("BeginSuspend on a host that does not suspend = %v, want ErrWorkspaceRefused", err)
	}

	if after := wsOf(t, a, ws.ID); after.State != workspace.StateRunning || after.Epoch != ws.Epoch {
		t.Errorf("a refused suspend moved the workspace to %s at epoch %d", after.State, after.Epoch)
	}

	// A SECOND WORKSPACE: its suspend request and its fork are refused outright.
	other, _ := runningWorkspace(t, a, g, "other")

	if err := a.RequestWorkspace(ctx, other.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a suspend request on a host that does not suspend = %v, want ErrWorkspaceRefused", err)
	}

	if back := wsOf(t, a, other.ID); back.Request != workspace.RequestNone {
		t.Errorf("a refused suspend request was recorded: %q", back.Request)
	}

	before, err := a.Workspaces(ctx, true, 1000)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := a.ForkWorkspace(ctx, other.ID, "forked", "", "test", 0, octocatOnTest); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("a fork of a workspace on a host that does not take views = %v, want ErrWorkspaceRefused", err)
	}

	if after, err := a.Workspaces(ctx, true, 1000); err != nil || len(after) != len(before) || len(before) != 2 {
		t.Errorf("a refused fork recorded a workspace: %d before, %d after (%v)", len(before), len(after), err)
	}
}

// A HOST IS RECORDED AS SUSPENDING ONLY WHERE THE WIRE COULD SAY IT: a claim from a node
// that runs no workspace, or from a pairing below the suspending wire, suspends nothing.
func TestAHostSuspendsOnlyWhereTheWireCouldSayIt(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	for name, c := range map[string]struct {
		runs     bool
		wire     int
		suspends bool
	}{
		"at the suspending wire": {true, SuspendsWireVersion, true},
		"below it":               {true, SuspendsWireVersion - 1, false},
		"running no workspace":   {false, SuspendsWireVersion, false},
	} {
		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = c.wire, c.wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = c.runs, true, wsStore
		reg.SuspendsWorkspaces = true

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("%s: RegisterNode: %v", name, err)
		}

		var caps map[string]workspaceCaps

		if err := a.db.View(ctx, func(tx querier) error {
			var err error
			caps, err = readWorkspaceCaps(ctx, tx)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if got := caps[wsHost].suspends; got != c.suspends {
			t.Errorf("%s: recorded suspending %t, want %t", name, got, c.suspends)
		}
	}
}

// A NODE BELOW THE WIRE THAT KNOWS WORKSPACES IS REFUSED ON A HOST HOLDING ANY (#1070):
// it would recover their VMMs as orphans. With none held, it registers.
func TestANodeThatDoesNotKnowWorkspacesIsRefusedWhereTheyRun(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	older := testRegistration(wsHost, config.ProviderFirecracker)
	older.VCPU, older.Memory = 8, 16*config.GiB
	older.WireMax, older.WireVersion = WorkspacesWireVersion-1, WorkspacesWireVersion-1

	runningWorkspace(t, a, g, "held")

	if _, err := a.RegisterNode(ctx, older); !errors.Is(err, ErrWorkspacesHeld) {
		t.Fatalf("a node below the workspaces wire on a host holding one registered: %v, want ErrWorkspacesHeld", err)
	}

	// A HOST HOLDING NONE takes it.
	elsewhere := testRegistration("ws-empty", config.ProviderFirecracker)
	elsewhere.VCPU, elsewhere.Memory = 8, 16*config.GiB
	elsewhere.WireMax, elsewhere.WireVersion = WorkspacesWireVersion-1, WorkspacesWireVersion-1

	if _, err := a.RegisterNode(ctx, elsewhere); err != nil {
		t.Errorf("a node below the workspaces wire on a host holding none: %v", err)
	}
}

// A FORK IS PLACED ONLY WHERE ITS COPY CAN BE MADE (#1070): with its source's host full,
// a host with room that does not say it suspends is not given it.
func TestAForkIsPlacedOnlyWhereItsCopyCanBeMade(t *testing.T) {
	ctx := t.Context()

	a := newBareAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	epoch, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	g := publishedGolden(t, a, epoch)

	if err := a.MarkGoldenShared(ctx, g.ID); err != nil {
		t.Fatalf("MarkGoldenShared: %v", err)
	}

	// THE SOURCE'S HOST FULL: four workspaces of two vCPU on its eight.
	source, _ := runningWorkspace(t, a, g, "source")
	for _, name := range []string{"second", "third", "fourth"} {
		runningWorkspace(t, a, g, name)
	}

	// A HOST WITH ROOM THAT RUNS WORKSPACES AND DOES NOT SAY IT SUSPENDS.
	other := testRegistration("ws-other", config.ProviderFirecracker)
	other.VCPU, other.Memory = 8, 16*config.GiB
	other.WireMax, other.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	other.RunsWorkspaces, other.BuildsGoldens, other.GoldenStore = true, true, wsStore

	otherEpoch, err := a.RegisterNode(ctx, other)
	if err != nil {
		t.Fatalf("RegisterNode ws-other: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, "ws-other", otherEpoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	if _, c, _, err := a.ForkWorkspace(ctx, source.ID, "forked", "", "test", 0, octocatOnTest); !errors.Is(err,
		ErrNoCapacity) {
		t.Fatalf("a fork whose only host with room does not suspend answered %v (placed on %q), want ErrNoCapacity",
			err, c.Node)
	}
}

// A RESUME IS PLACED ONLY WHERE ITS GENERATION CAN STILL BE LOADED, and that is asked
// before the generation is claimed: a host re-registered with no fingerprint for its
// image leaves the generation eligible, and the resume is placed once it has one.
func TestAResumeChecksItsHostBeforeClaimingItsGeneration(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "moved")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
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

	// THE HOST RESTARTS: its fingerprint was asked under the registration before.
	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	if _, err := a.RegisterNode(ctx, reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a resume on a host with no fingerprint under its registration answered %v, want ErrNoCapacity", err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationEligible {
		t.Fatalf("a refused resume left the generation %s, want eligible", got.State)
	}

	// A HOST THAT NO LONGER SAYS IT SUSPENDS, its fingerprint matching, is placed no
	// resume (#1070).
	quiet := reg
	quiet.SuspendsWorkspaces = false

	quietEpoch, err := a.RegisterNode(ctx, quiet)
	if err != nil {
		t.Fatalf("RegisterNode without suspending: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, quietEpoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a resume on a host that does not suspend answered %v, want ErrNoCapacity", err)
	}

	// BELOW THE RESTORE BARRIER'S WIRE, its fingerprint matching: a node that would release
	// a fork it never proved unique is placed no resume (#938).
	older := reg
	older.WireMax, older.WireVersion = WorkspaceWireVersion-1, WorkspaceWireVersion-1

	olderEpoch, err := a.RegisterNode(ctx, older)
	if err != nil {
		t.Fatalf("RegisterNode below the barrier: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, olderEpoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a resume on a host below the restore barrier's wire answered %v, want ErrNoCapacity", err)
	}

	next, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, next, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, claimed, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err != nil || claimed.State != workspace.GenerationClaimed {
		t.Fatalf("a resume once the host's fingerprint matched answered %v, generation %s", err, claimed.State)
	}
}

// THE REAPER NEVER TOUCHES A WORKSPACE COMPUTE, however long it goes unrenewed: it
// has no TTL, and silence proves nothing about a VMM.
func TestTheReaperNeverTouchesAWorkspace(t *testing.T) {
	clock := time.Now()
	now := func() time.Time { return clock }

	a, epoch := newWorkspaceAllocator(t, WithClock(now), WithLeaseTTL(time.Second))
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "long-lived")

	clock = clock.Add(24 * time.Hour)

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	got, err := a.WorkspaceCompute(t.Context(), c.ID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.Phase != workspace.PhaseRunning {
		t.Fatalf("a day past the lease TTL the compute is %s, want running", got.Phase)
	}

	if w, err := a.Workspace(t.Context(), ws.ID); err != nil || w.State != workspace.StateRunning {
		t.Fatalf("a day past the lease TTL the workspace is %+v (%v)", w.State, err)
	}

	if u, err := a.Usage(t.Context()); err != nil || u.VCPU != g.VCPU {
		t.Fatalf("a day past the lease TTL the deployment charges %+v (%v), want %d vCPU", u, err, g.VCPU)
	}
}

// CAPACITY COMES BACK ONLY ON PROOF, and an operator's assertion only on a host it
// has decommissioned.
func TestAWorkspaceComputeIsReleasedOnlyOnProof(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "proved")

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, "", ""); !errors.Is(err, ErrNoProof) {
		t.Fatalf("a release with no proof answered %v, want ErrNoProof", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); !errors.Is(err, ErrNoProof) {
		t.Fatalf("an operator's assertion on a host still in the fleet answered %v, want ErrNoProof", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch+7, workspace.ProofTeardownStopped, ""); !errors.Is(err, ErrFenced) {
		t.Fatalf("a release under a stale epoch answered %v, want ErrFenced", err)
	}

	if u := usedOf(t, a); u.VCPU != g.VCPU {
		t.Fatalf("a refused release changed the charge to %d vCPU", u.VCPU)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if u, err := a.Usage(t.Context()); err != nil || u.VCPU != 0 {
		t.Fatalf("after the proof the deployment charges %+v (%v), want nothing", u, err)
	}
}

// A GENERATION RUNS AT MOST ONCE: eligible only once its source is proved gone, and
// a claim is never undone, however a resume is retried.
func TestAGenerationRunsAtMostOnce(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "suspended")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	gen, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	ev := workspace.GenerationEvidence{
		Workspace: ws.ID, Generation: gen.ID, Source: c.ID, Fingerprint: wsFingerprint, Record: "r", State: "s",
		Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}

	if err := a.CompleteGeneration(ctx, gen.ID, ev); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	// NOT ELIGIBLE WHILE ITS SOURCE MAY RUN.
	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationComplete {
		t.Fatalf("before its source is proved gone the generation is %s, want complete", got.State)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	ws = wsOf(t, a, ws.ID)
	if ws.State != workspace.StateSuspended || ws.VolumeHolder != gen.ID {
		t.Fatalf("after its source is proved gone the workspace is %s holding %s, want suspended holding %s",
			ws.State, ws.VolumeHolder, gen.ID)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	first, claimed, err := a.BeginResume(ctx, ws.ID, ws.Epoch)
	if err != nil {
		t.Fatalf("BeginResume: %v", err)
	}

	if claimed.State != workspace.GenerationClaimed || claimed.ClaimedBy != first.ID {
		t.Fatalf("the resume left the generation %s claimed by %s", claimed.State, claimed.ClaimedBy)
	}

	// THE SAME RESUME RETRIED, from the epoch it was first read at, is refused: its
	// answer was lost, not its claim.
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err == nil {
		t.Fatalf("a resume retried after its claim claimed again")
	}

	// AND A RESUME THAT ENDED WITHOUT RUNNING DOES NOT MAKE THE GENERATION LOADABLE.
	if err := a.MarkComputeRefused(ctx, first.ID, first.Epoch, "refused", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationClaimed {
		t.Fatalf("a refused resume moved its claimed generation to %s", got.State)
	}

	ws = wsOf(t, a, ws.ID)
	if ws.State != workspace.StateNeedsRecovery {
		t.Fatalf("a resume that ended left the workspace %s, want needs_recovery", ws.State)
	}
}

// EVIDENCE IS ACCEPTED ONLY FROM THE NODE PROCESS HOLDING THE BUILD, and only when
// it describes that build.
func TestGoldenEvidenceIsAcceptedOnlyFromItsBuilder(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch := launchedAndRunning(t, a, b.ID, b.Epoch)

	good := evidenceFor(g, b.ID)

	for name, try := range map[string]func() error{
		"another process": func() error {
			return a.RecordGoldenEvidence(ctx, b.ID, epoch, "incarnation-two", wsDeployment, good)
		},
		"another deployment": func() error {
			return a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, "someone-else", good)
		},
		"another builder": func() error {
			ev := good
			ev.Builder = strings.Repeat("f", 32)

			return a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, ev)
		},
		"another scope": func() error {
			ev := good
			ev.Scope = "acme/other"

			return a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, ev)
		},
		"a missing digest": func() error {
			ev := good
			ev.Memory = ""

			return a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, ev)
		},
	} {
		if err := try(); !errors.Is(err, ErrEvidenceRefused) {
			t.Errorf("evidence from %s answered %v, want ErrEvidenceRefused", name, err)
		}
	}

	if got := goldenOf(t, a, g.ID); got.State != workspace.GoldenBuilding {
		t.Fatalf("refused evidence moved the golden to %s", got.State)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, good); err != nil {
		t.Fatalf("the builder's own evidence: %v", err)
	}

	// NOT PUBLISHED WHILE ITS BUILDER MAY RUN.
	if err := a.PublishGolden(ctx, g.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("publishing with the builder running answered %v, want a refusal", err)
	}
}

// A RETIRED GOLDEN IS REMOVED ONLY WHEN NOTHING RESTORED FROM IT IS STILL CHARGED.
func TestAGoldenIsRemovedOnlyOnceNothingHoldsIt(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "holder")

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("removing a golden a running workspace was restored from answered %v, want a refusal", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval once nothing holds it: %v", err)
	}

	if err := a.FinishGoldenRemoval(ctx, g.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("finishing a removal with a copy still present answered %v, want a refusal", err)
	}

	builders, err := a.GoldenBuilders(ctx)
	if err != nil || !builders[g.BuilderCompute] {
		t.Fatalf("a golden being removed must keep its family from the sweep: %v (%v)", builders, err)
	}
}

// ONLY AN EXPLICIT REQUEST MOVES A WORKSPACE, and one that does not fit its state is
// refused.
func TestOnlyAFittingRequestIsRecorded(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "requests")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("resuming a running workspace answered %v, want a refusal", err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, ""); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a request naming nobody answered %v, want a refusal", err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	// A DESTROY OUTRANKS THE SUSPEND OUTSTANDING.
	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "ops"); err != nil {
		t.Fatalf("destroy over an outstanding suspend: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestDestroy || got.RequestedBy != "ops" {
		t.Fatalf("the workspace holds request %q by %q, want destroy by ops", got.Request, got.RequestedBy)
	}
}

// EVERY QUERY THAT SUMS CAPACITY OR COUNTS WHAT HOLDS A HOST READS THE WORKSPACE
// COMPUTES TOO. A capacity sum that read leases alone would sell a running
// workspace's room, so this holds the whole query set to it rather than a list of
// names that a new query would not be on.
func TestEveryCapacitySumCountsWorkspaceComputes(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "state", "queries", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("read the query set: %v (%d files)", err, len(files))
	}

	sums := regexp.MustCompile(`(?i)SUM\((?:[a-z]+\.)?(vcpu|memory)\)`)
	counted := 0

	// THE ONE EXCEPTION, and why: a target's share is a ceiling for the tiers of one
	// target, and a workspace belongs to no target.
	exempt := map[string]bool{"UsageByTier": true}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}

		for _, q := range strings.Split(string(data), "-- name: ")[1:] {
			name := strings.Fields(q)[0]
			body := q

			if !strings.Contains(body, "FROM leases") || exempt[name] {
				continue
			}

			// AN EMPTINESS TEST written as "no open lease holds it" (a pool host's idleness
			// and its release's clearance) is a count of what holds a host, by another name.
			if strings.Contains(body, "NOT EXISTS (SELECT 1 FROM leases") {
				counted++

				if !strings.Contains(body, "workspace_computes") {
					t.Errorf("%s (%s) judges a host empty by its leases alone; a workspace's compute holds it too",
						name, filepath.Base(file))
				}

				continue
			}

			// A COUNT OF WHAT HOLDS A HOST, which a decommission, a placement change and
			// a pool release each read as "is it empty"; a listing of one kind of lease
			// (force-destroy's, a remote fallback's shapes) is not one.
			holdings := strings.HasPrefix(name, "Count") && (strings.Contains(name, "Outstanding") ||
				strings.Contains(name, "LiveWork") || strings.Contains(name, "Holdings"))

			if !sums.MatchString(body) && !holdings {
				continue
			}

			counted++

			if !strings.Contains(body, "workspace_computes") {
				t.Errorf("%s (%s) sums capacity or counts a host's holdings from leases alone; a workspace's "+
					"compute holds its host's room too", name, filepath.Base(file))
			}
		}
	}

	if counted < 6 {
		t.Fatalf("found only %d capacity queries; the scan has stopped seeing them", counted)
	}
}

// THE CLAIM ITSELF REFUSES A GENERATION THAT IS NOT ELIGIBLE, in the statement and
// not only in the read before it: two guards, each of which holds a generation to one
// run if the other were lost, so each is pinned on its own.
func TestAGenerationThatRanIsNeverClaimedAgain(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "claimed-once")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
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

	// THE GENERATION RAN, as a resume whose ledger write was lost would leave it.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := state.WriteQueries(tx).SetWorkspaceGenerationState(ctx, ledgerdb.SetWorkspaceGenerationStateParams{
			ID: gen.ID, FromState: string(workspace.GenerationEligible), ToState: string(workspace.GenerationConsumed),
		})

		return err
	}); err != nil {
		t.Fatalf("mark the generation consumed: %v", err)
	}

	// THE STATEMENT: claiming it directly changes nothing.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := state.WriteQueries(tx).ClaimWorkspaceGeneration(ctx, ledgerdb.ClaimWorkspaceGenerationParams{
			ID: gen.ID, ClaimedBy: strings.Repeat("e", 32), ClaimedAt: "t",
		})
		if err != nil {
			return err
		}

		if rows != 0 {
			t.Errorf("the claim statement took a consumed generation (%d rows)", rows)
		}

		return nil
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	// AND THE RESUME: refused, nothing placed.
	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err == nil {
		t.Fatalf("a resume claimed a generation that already ran")
	}

	if u, err := a.Usage(ctx); err != nil || u.VCPU != 0 {
		t.Fatalf("a refused resume left %+v (%v) charged", u, err)
	}
}

func wsOf(t *testing.T, a *Allocator, id string) workspace.Workspace {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("Workspace %s: %v", id, err)
	}

	return ws
}

func genOf(t *testing.T, a *Allocator, id string) workspace.Generation {
	t.Helper()

	g, err := a.Generation(t.Context(), id)
	if err != nil {
		t.Fatalf("Generation %s: %v", id, err)
	}

	return g
}

func goldenOf(t *testing.T, a *Allocator, id string) workspace.Golden {
	t.Helper()

	g, err := a.Golden(t.Context(), id)
	if err != nil {
		t.Fatalf("Golden %s: %v", id, err)
	}

	return g
}

func usedOf(t *testing.T, a *Allocator) Usage {
	t.Helper()

	u, err := a.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}

	return u
}

// launchedAndRunning records a compute launching by wsHolder and then running, and
// answers its epoch.
func launchedAndRunning(t *testing.T, a *Allocator, id string, epoch int64) int64 {
	t.Helper()

	epoch, err := a.MarkComputeLaunching(t.Context(), id, epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(t.Context(), id, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	return epoch
}

// AN OPERATOR MAY ASSERT A COMPUTE GONE ONLY ON A HOST IT DECOMMISSIONED, and a
// workspace compute does not hold that decommission back: the way out for a machine
// lost for good. A host merely not live is could-not-tell, since a control-plane start
// marks every host so.
func TestAnOperatorMayAssertGoneOnlyOnADecommissionedHost(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "lost-host")

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); !errors.Is(err, ErrNoProof) {
		t.Fatalf("an assertion about a host in contact answered %v, want ErrNoProof", err)
	}

	if err := a.NodeGone(ctx, wsHost, epoch); err != nil {
		t.Fatalf("NodeGone: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); !errors.Is(err, ErrNoProof) {
		t.Fatalf("an assertion about a host merely not live answered %v, want ErrNoProof", err)
	}

	if _, err := a.Decommission(ctx, DecommissionRequest{Node: wsHost, Actor: "ops", Force: true}); err != nil {
		t.Fatalf("a decommission held back by a workspace compute alone: %v", err)
	}

	if u := usedOf(t, a); u.VCPU != g.VCPU {
		t.Fatalf("a decommission released the workspace's charge: %d vCPU charged, want %d", u.VCPU, g.VCPU)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); err != nil {
		t.Fatalf("an assertion about a decommissioned host: %v", err)
	}

	if got, err := a.WorkspaceCompute(ctx, c.ID); err != nil || got.GoneProof != workspace.ProofOperatorForced ||
		got.Operator != "ops" {
		t.Fatalf("the compute was released as %+v (%v), want the operator's assertion recorded", got, err)
	}

	if u := usedOf(t, a); u.VCPU != 0 {
		t.Fatalf("after the assertion the deployment charges %d vCPU", u.VCPU)
	}
}

// A DESTROY RECORDED WHILE A START IS IN FLIGHT OUTLIVES THE START: finishing it
// clears only the request it answered, and a start answers none.
func TestADestroyRecordedMidStartSurvivesTheStart(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, c := createWorkspace(t, a, g, "mid-start")

	launchedAndRunning(t, a, c.ID, c.Epoch)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	if err := a.FinishStart(ctx, ws.ID, ws.Epoch, c.ID); err != nil {
		t.Fatalf("FinishStart: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.State != workspace.StateRunning || got.Request != workspace.RequestDestroy {
		t.Fatalf("finishing the start left the workspace %s with request %q, want running with the destroy kept",
			got.State, got.Request)
	}
}

// A WORKSPACE IS PLACED ONLY ON A HOST THAT READS ITS NETWORK: one registered between
// the workspace wire and the network's would start it with no list, so it is no
// candidate, while the same host at the network's wire is.
func TestAWorkspaceIsPlacedOnlyWhereItsNetworkIsRead(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	at := func(wire int) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = wire, wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces = true

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode at %d: %v", wire, err)
		}

		if err := a.RecordNodeFingerprint(ctx, wsHost, e, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}
	}

	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "networked", GoldenID: g.ID, CreatedBy: "test",
	}

	at(WorkspacesWireVersion)

	if _, _, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a create on a host below the network's wire answered %v, want ErrNoCapacity", err)
	}

	at(WorkspaceWireVersion)

	if _, _, err := a.CreateWorkspace(ctx, req); err != nil {
		t.Fatalf("a create on a host at the network's wire answered %v", err)
	}
}

// A WORKSPACE IS RECORDED WITH ITS NETWORK, which reads back as it was asked; one a node
// could not apply is refused before anything is placed. (A fork records its source's:
// TestAForkIsRecordedOnlyForTheSourcesProvedOwner.)
func TestAWorkspaceIsRecordedWithItsNetwork(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "listed", GoldenID: g.ID, CreatedBy: "test",
		Network: workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}},
	}

	ws, _, err := a.CreateWorkspace(ctx, req)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	got, err := workspace.ParseNetwork(wsOf(t, a, ws.ID).Network)
	if err != nil || len(got.Allow) != 1 || got.Allow[0] != "registry.npmjs.org" || len(got.PreviewPorts) != 1 ||
		got.PreviewPorts[0] != 3000 {
		t.Fatalf("the recorded network reads %+v, %v", got, err)
	}

	bad := req
	bad.Name, bad.Network = "unreadable", workspace.Network{Allow: []string{"not a name!"}}

	if _, _, err := a.CreateWorkspace(ctx, bad); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a create with a list no node could apply answered %v, want ErrWorkspaceRefused", err)
	}
}

// THE SAME REQUEST AGAIN IS THE SAME ACT: who asked first, and the epoch, stand, so
// two removals racing record one.
func TestTheSameRequestAgainRecordsNothingMore(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "again")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}
	first := wsOf(t, a, ws.ID)

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "hubot"); err != nil {
		t.Fatalf("the same request again: %v", err)
	}
	again := wsOf(t, a, ws.ID)

	if again.Epoch != first.Epoch || again.RequestedBy != "octocat" || again.RequestedAt != first.RequestedAt {
		t.Errorf("the same request again moved the record: epoch %d to %d, by %q, at %q to %q", first.Epoch,
			again.Epoch, again.RequestedBy, first.RequestedAt, again.RequestedAt)
	}
}

// A DESTROY ASKED OF A WORKSPACE ALREADY BEING DESTROYED, with no request of its
// own (a restore that never started), records nothing either.
func TestADestroyOfAWorkspaceBeingDestroyedRecordsNothing(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, c := createWorkspace(t, a, g, "never-started")

	if err := a.MarkComputeRefused(ctx, c.ID, c.Epoch, "the restore never started", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}
	before := wsOf(t, a, ws.ID)
	if before.State != workspace.StateDestroying || before.Request != workspace.RequestNone {
		t.Fatalf("a restore that never started left the workspace %s with request %q", before.State, before.Request)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("a destroy of a workspace being destroyed: %v", err)
	}
	after := wsOf(t, a, ws.ID)

	if after.Epoch != before.Epoch || after.Request != workspace.RequestNone || after.RequestedBy != "" {
		t.Errorf("a destroy of a workspace being destroyed was recorded: epoch %d to %d, request %q by %q",
			before.Epoch, after.Epoch, after.Request, after.RequestedBy)
	}
}

// A SUSPEND ASKED AGAIN WHILE IT IS CARRIED OUT is the one already asked; one left on
// a workspace that needs recovery is no act, and asking again is refused.
func TestASuspendAskedAgainIsTheSameActOnlyWhileCarriedOut(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "suspending")

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}
	cur := wsOf(t, a, ws.ID)
	gen, err := a.BeginSuspend(ctx, ws.ID, cur.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}
	before := wsOf(t, a, ws.ID)
	if before.State != workspace.StateSuspending {
		t.Fatalf("a begun suspend left the workspace %s", before.State)
	}
	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "hubot"); err != nil {
		t.Errorf("a suspend asked again while suspending: %v", err)
	}
	if after := wsOf(t, a, ws.ID); after.Epoch != before.Epoch || after.RequestedBy != "octocat" {
		t.Errorf("a suspend asked again while suspending moved the record: epoch %d to %d, by %q", before.Epoch,
			after.Epoch, after.RequestedBy)
	}

	if err := a.AbortSuspend(ctx, ws.ID, before.Epoch, gen.ID, false, "the VMM ended"); err != nil {
		t.Fatalf("AbortSuspend: %v", err)
	}
	if cur := wsOf(t, a, ws.ID); cur.State != workspace.StateNeedsRecovery || cur.Request != workspace.RequestSuspend {
		t.Fatalf("an aborted suspend left %s with request %q", cur.State, cur.Request)
	}
	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a suspend of a workspace that needs recovery answered %v; want a refusal", err)
	}
}

// A NODE BELOW THE HELD NETWORK'S WIRE IS REFUSED ON A HOST HOLDING A WORKSPACE'S VMM
// (#1070): it would recover an unproved fork with its namespace open. A golden build
// boots, and holds its host only to the wire that knows workspaces.
func TestANodeThatDoesNotHoldAForksNetworkIsRefusedWhereOneRuns(t *testing.T) {
	ctx := t.Context()

	older := testRegistration(wsHost, config.ProviderFirecracker)
	older.VCPU, older.Memory = 8, 16*config.GiB
	older.WireMax, older.WireVersion = WorkspaceRecoveryWireVersion-1, WorkspaceRecoveryWireVersion-1

	building, _ := newWorkspaceAllocator(t)

	if _, _, err := building.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	}); err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if _, err := building.RegisterNode(ctx, older); err != nil {
		t.Errorf("a node at wire %d on a host building a golden was refused: %v", older.WireVersion, err)
	}

	// A PLACED ONE WAS NEVER ASKED OF THE HOST, and holds it to nothing.
	placed, placedEpoch := newWorkspaceAllocator(t)
	createWorkspace(t, placed, publishedGolden(t, placed, placedEpoch), "placed")

	if _, err := placed.RegisterNode(ctx, older); err != nil {
		t.Errorf("a node at wire %d on a host whose only workspace is placed was refused: %v", older.WireVersion, err)
	}

	running, epoch := newWorkspaceAllocator(t)
	runningWorkspace(t, running, publishedGolden(t, running, epoch), "held")

	if _, err := running.RegisterNode(ctx, older); !errors.Is(err, ErrWorkspacesHeld) ||
		!strings.Contains(err.Error(), fmt.Sprintf("below %d", WorkspaceRecoveryWireVersion)) {
		t.Errorf("a node at wire %d on a host running a workspace registered: %v, want ErrWorkspacesHeld below %d",
			older.WireVersion, err, WorkspaceRecoveryWireVersion)
	}

	// A NODE BETWEEN THE RECOVERY FLOOR AND THE TOKEN'S WIRE RECOVERS IT AS THE LEDGER SAYS
	// (#1001), and only goes without the token's renewal, so a server-first upgrade does
	// not stop it.
	short := older
	short.WireMax, short.WireVersion = WorkspaceWireVersion-1, WorkspaceWireVersion-1

	if _, err := running.RegisterNode(ctx, short); err != nil {
		t.Errorf("a node at wire %d on a host running a workspace was refused: %v", short.WireVersion, err)
	}
}

// A SUSPEND IS ASKED ONLY OF A HOST AT THE WIRE A SEALED SUSPEND AND ITS RESUME ARE SENT
// AT (#1070, #514), AND AT THE WORKSPACES' (#1320): a host below the sealed suspend's wire is
// recorded as suspending nothing, since a generation it made would be written in the clear,
// and one at it but below the workspaces' wire is not asked, since its resume could not run.
func TestASuspendIsAskedOnlyWhereItsResumeCanRun(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	for name, c := range map[string]struct {
		wire int
		ok   bool
		want string
	}{
		"at both wires": {WorkspaceWireVersion, true, ""},
		"at the sealed suspend's wire, below the workspaces'": {SuspendsWireVersion, false, "below the 84 it needs"},
		"below the sealed suspend's wire":                     {SuspendsWireVersion - 1, false, "does not suspend"},
	} {
		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = c.wire, c.wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces = true

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("%s: RegisterNode: %v", name, err)
		}

		err := a.db.View(ctx, func(tx querier) error {
			return hostSuspends(ctx, tx, wsHost, "suspend a workspace", max(SuspendsWireVersion, WorkspaceWireVersion))
		})

		switch {
		case c.ok && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case !c.ok && (!errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: answered %v, want a refusal saying %q", name, err, c.want)
		}
	}
}

// destroyingWorkspace is a workspace in destroying whose one compute ended refused: never
// handed to a host, or handed to one (and, with retried, answered unattempted and handed
// over again) and then refused.
func destroyingWorkspace(t *testing.T, a *Allocator, g workspace.Golden, name string, handed, retried bool) string {
	t.Helper()

	ctx := t.Context()
	ws, c := createWorkspace(t, a, g, name)
	epoch := c.Epoch

	if handed {
		var err error

		if epoch, err = a.MarkComputeLaunching(ctx, c.ID, epoch, wsHolder); err != nil {
			t.Fatalf("MarkComputeLaunching: %v", err)
		}

		if retried {
			first := dispatchOf(t, a, ws.ID)

			if err := a.MarkComputeUnattempted(ctx, c.ID, epoch); err != nil {
				t.Fatalf("MarkComputeUnattempted: %v", err)
			}

			now, err := a.WorkspaceCompute(ctx, c.ID)
			if err != nil {
				t.Fatal(err)
			}

			a.now = func() time.Time { return time.Now().Add(time.Hour) }

			if epoch, err = a.MarkComputeLaunching(ctx, c.ID, now.Epoch, wsHolder); err != nil {
				t.Fatalf("MarkComputeLaunching again: %v", err)
			}

			// THE FIRST HANDOVER IS KEPT, never written again.
			if again := dispatchOf(t, a, ws.ID); again != first {
				t.Errorf("the dispatch record moved from %+v to %+v on a second handover", first, again)
			}
		}
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.BeginDestroy(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch); err != nil {
		t.Fatalf("BeginDestroy: %v", err)
	}

	if err := a.MarkComputeRefused(ctx, c.ID, epoch, "nothing started", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	return ws.ID
}

// dispatchOf is a workspace's dispatch record.
func dispatchOf(t *testing.T, a *Allocator, id string) ledgerdb.ReadWorkspaceDispatchRow {
	t.Helper()

	var row ledgerdb.ReadWorkspaceDispatchRow

	if err := a.db.View(t.Context(), func(tx querier) error {
		var err error
		row, err = state.ReadQueries(tx).ReadWorkspaceDispatch(t.Context(), id)

		return err
	}); err != nil {
		t.Fatalf("read the dispatch of %s: %v", id, err)
	}

	return row
}

// decommission takes a host out of the fleet on the operator's word.
func decommission(t *testing.T, a *Allocator, node string) {
	t.Helper()

	if _, err := a.Decommission(t.Context(), DecommissionRequest{Node: node, Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission %s: %v", node, err)
	}
}

// A DESTROY IS SETTLED WITHOUT A DISCARD ONLY ON A PROOF THE LEDGER HOLDS (#1085), and
// only once no host of its store remains to discard it: a workspace none of whose starts
// was ever handed to a host has no checkout; one whose start was handed to a host may
// have one, even after a later attempt was answered unattempted, and so may one whose
// start was not store-checked; and its store's loss settles it only on an operator's
// acknowledgement, refused while a host is on the store, which shows it store_lost,
// never destroyed.
func TestADestroyIsSettledWithoutADiscardOnlyOnTheLedgersProof(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	never := destroyingWorkspace(t, a, g, "never", false, false)
	handed := destroyingWorkspace(t, a, g, "handed", true, false)
	retried := destroyingWorkspace(t, a, g, "retried", true, true)
	unchecked := destroyingWorkspace(t, a, g, "unchecked", true, false)

	// A START HANDED TO A HOST BEFORE THE STORE'S WIRE, as migration 96 records one.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_dispatches SET store_checked = 0 WHERE workspace_id = $1`,
			unchecked)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	// A HOST OF THE STORE REMAINS, and is asked to discard.
	if err := a.FinishDestroy(ctx, never, wsOf(t, a, never).Epoch, workspace.DestroyNeverDispatched); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("FinishDestroy as never dispatched while a host is on its store = %v, want refused", err)
	}

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "the host burned"); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("an acknowledgement of a store a host is still on = %v, want refused", err)
	}

	// A HOST THAT NO LONGER SAYS IT IS ON THE STORE, as one whose probe of it failed, is
	// still on it: it ran a VMM there.
	registerOnStore(t, a, "")

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "the host burned"); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("an acknowledgement of a store a host ran a VMM on = %v, want refused", err)
	}

	decommission(t, a, wsHost)

	if err := a.FinishDestroy(ctx, never, wsOf(t, a, never).Epoch, workspace.DestroyNeverDispatched); err != nil {
		t.Fatalf("FinishDestroy of one never handed to a host: %v", err)
	}

	if got := wsOf(t, a, never); got.State != workspace.StateDestroyed ||
		got.DestroyProof != workspace.DestroyNeverDispatched || got.ShownState() != "destroyed" {
		t.Errorf("it is %s on %q, shown %s; want destroyed on never_dispatched", got.State, got.DestroyProof,
			got.ShownState())
	}

	for _, id := range []string{handed, retried} {
		if err := a.FinishDestroy(ctx, id, wsOf(t, a, id).Epoch, workspace.DestroyNeverDispatched); !errors.Is(err,
			ErrWorkspaceRefused) {
			t.Errorf("FinishDestroy of %s, once handed to a host, as never dispatched = %v, want refused", id, err)
		}

		if err := a.FinishDestroy(ctx, id, wsOf(t, a, id).Epoch, workspace.DestroyStoreLost); !errors.Is(err,
			ErrWorkspaceRefused) {
			t.Errorf("FinishDestroy of %s on a store nobody acknowledged lost = %v, want refused", id, err)
		}
	}

	ack, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "the host burned")
	if err != nil {
		t.Fatalf("AcknowledgeLostStore: %v", err)
	}

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "again"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a second open acknowledgement = %v, want refused", err)
	}

	if err := a.FinishDestroy(ctx, unchecked, wsOf(t, a, unchecked).Epoch, workspace.DestroyStoreLost); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("FinishDestroy on the loss of a store a start was not checked against = %v, want refused", err)
	}

	for _, id := range []string{handed, retried} {
		if err := a.FinishDestroy(ctx, id, wsOf(t, a, id).Epoch, workspace.DestroyStoreLost); err != nil {
			t.Fatalf("FinishDestroy of %s on the acknowledged loss: %v", id, err)
		}
	}

	got := wsOf(t, a, handed)
	if got.DestroyProof != workspace.DestroyStoreLost || got.ShownState() != workspace.StoreLostState ||
		got.DestroyProof.Describe() != "discard not performed: store acknowledged lost" {
		t.Errorf("it is %s on %q, shown %s, described %q; want store_lost", got.State, got.DestroyProof,
			got.ShownState(), got.DestroyProof.Describe())
	}

	// EVERY READER SAYS SO: the list and the owner's list, ended ones included.
	all, err := a.Workspaces(ctx, true, 50)
	if err != nil {
		t.Fatal(err)
	}

	mine, err := a.WorkspacesOfOwner(ctx, 583231, true, 50)
	if err != nil {
		t.Fatal(err)
	}

	for name, list := range map[string][]workspace.Workspace{"Workspaces": all, "WorkspacesOfOwner": mine} {
		shown := map[string]string{}
		for idx := range list {
			shown[list[idx].ID] = list[idx].ShownState()
		}

		if shown[handed] != workspace.StoreLostState || shown[never] != "destroyed" {
			t.Errorf("%s shows the lost one %q and the never-started one %q", name, shown[handed], shown[never])
		}
	}

	if ack.ID == "" || ack.Store != wsStore {
		t.Errorf("the acknowledgement is %+v", ack)
	}
}

// AN ACKNOWLEDGEMENT ABOUT AN EARLIER STATE NEVER SETTLES A CHECKOUT ONCE THE STORE CAME
// BACK (#1085): a registration naming the store ends it, so a destroy waits for a
// discard, whatever becomes of that host after.
func TestAStoreThatCameBackIsNotLost(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	since := destroyingWorkspace(t, a, publishedGolden(t, a, epoch), "since", true, false)

	decommission(t, a, wsHost)

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "the host burned"); err != nil {
		t.Fatalf("AcknowledgeLostStore: %v", err)
	}

	// THE STORE COMES BACK on another host, which then goes too.
	back := testRegistration("ws-back", config.ProviderFirecracker)
	back.VCPU, back.Memory = 8, 16*config.GiB
	back.WireMax, back.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	back.RunsWorkspaces, back.BuildsGoldens, back.GoldenStore = true, true, wsStore

	if _, err := a.RegisterNode(ctx, back); err != nil {
		t.Fatalf("RegisterNode ws-back: %v", err)
	}

	decommission(t, a, "ws-back")

	if lost, err := a.StoreAcknowledgedLost(ctx, wsStore); err != nil || lost {
		t.Errorf("a store a host registered since its acknowledgement is lost %t (%v), want not", lost, err)
	}

	if err := a.FinishDestroy(ctx, since, wsOf(t, a, since).Epoch, workspace.DestroyStoreLost); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), "not acknowledged lost") {
		t.Errorf("FinishDestroy on an acknowledgement a registration ended = %v, want refused", err)
	}
}

// registerOnStore registers the workspace host again, on store ("" for one whose probe
// of its store failed), and answers its epoch.
func registerOnStore(t *testing.T, a *Allocator, store string) int64 {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = store != "", store != "", store
	reg.SuspendsWorkspaces = store != ""

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode on %q: %v", store, err)
	}

	return epoch
}

// WHY A RUNNING WORKSPACE HAS NO REPOSITORY TOKEN IS AN OBSERVATION (#1001): recorded and
// cleared without moving the workspace's epoch, so it fences no decision a controller
// read the row for, and only a reason from the closed set is kept, never anything else.
func TestATokenRefusalIsRecordedWithoutMovingTheEpoch(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "refused")
	before := wsOf(t, a, ws.ID)

	if err := a.SetWorkspaceTokenRefusal(ctx, ws.ID, workspace.TokenNoWriteAccess); err != nil {
		t.Fatalf("SetWorkspaceTokenRefusal: %v", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.TokenRefusal != workspace.TokenNoWriteAccess || got.Epoch != before.Epoch ||
		got.UpdatedAt != before.UpdatedAt {
		t.Errorf("after the refusal the workspace says %q at epoch %d (updated %s), want %q at %d (%s)",
			got.TokenRefusal, got.Epoch, got.UpdatedAt, workspace.TokenNoWriteAccess, before.Epoch, before.UpdatedAt)
	}

	if err := a.SetWorkspaceTokenRefusal(ctx, ws.ID, "ghs_not-a-reason"); err == nil ||
		strings.Contains(err.Error(), "ghs_") {
		t.Errorf("a value outside the reasons was recorded, or echoed: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.TokenRefusal != workspace.TokenNoWriteAccess {
		t.Errorf("a refused value replaced the reason: %q", got.TokenRefusal)
	}

	if err := a.SetWorkspaceTokenRefusal(ctx, ws.ID, ""); err != nil {
		t.Fatalf("clear the refusal: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.TokenRefusal != "" || got.Epoch != before.Epoch {
		t.Errorf("after the clear the workspace says %q at epoch %d", got.TokenRefusal, got.Epoch)
	}
}

// A HOST THAT SAYS IT IS ON ANOTHER STORE HAS LEFT THIS ONE (#1085): its acknowledgement
// and its destroy's settlement need no decommission, while one that says no store at all
// is still counted where it ran.
func TestAHostThatMovedStoresHasLeftTheOldOne(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	ws := destroyingWorkspace(t, a, publishedGolden(t, a, epoch), "moved", true, false)

	registerOnStore(t, a, "ceph:00000000-0000-0000-0000-000000000000/elsewhere")

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "operator ops", "the pool is gone"); err != nil {
		t.Fatalf("AcknowledgeLostStore with its host moved to another store: %v", err)
	}

	if err := a.FinishDestroy(ctx, ws, wsOf(t, a, ws).Epoch, workspace.DestroyStoreLost); err != nil {
		t.Errorf("FinishDestroy with its host moved to another store: %v", err)
	}
}

// A HOST THAT FORKS AND DOES NOT SUSPEND IS PLACED VIEWS AND FORKS, AND NO SUSPEND (#1150):
// forking is its own capability, so a backend that forks before it suspends (Firecracker)
// is given what it can do and refused what it cannot.
func TestAHostThatForksAndDoesNotSuspendIsGivenForksOnly(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	source, _ := runningWorkspace(t, a, g, "source")

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	// AT THE WORKSPACES' OWN WIRE TOO, which is above the forks' (#1191).
	wire := max(ForksWireVersion, WorkspaceWireVersion)
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.ForksWorkspaces = true

	next, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, next, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	if _, c, view, err := a.ForkWorkspace(ctx, source.ID, "forked", "", "test", 0, octocatOnTest); err != nil ||
		c.Node != wsHost || view.Node != wsHost {
		t.Fatalf("a fork on a host that forks = %v, its compute on %q and its view on %q", err, c.Node, view.Node)
	}

	if err := a.RequestWorkspace(ctx, source.ID, workspace.RequestSuspend, "octocat"); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("a suspend request on a host that forks and does not suspend = %v, want ErrWorkspaceRefused", err)
	}
}

// A HOST IS RECORDED AS FORKING ONLY WHERE THE WIRE COULD SAY IT, and whenever it suspends:
// a backend that suspends forks too.
func TestAHostForksOnlyWhereTheWireCouldSayIt(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	for name, c := range map[string]struct {
		runs, forks, suspends bool
		wire                  int
		want                  bool
	}{
		"forking":                            {true, true, false, ForksWireVersion, true},
		"forking below the forking wire":     {true, true, false, ForksWireVersion - 1, false},
		"suspending":                         {true, false, true, SuspendsWireVersion, true},
		"suspending below the suspends wire": {true, false, true, SuspendsWireVersion - 1, true},
		"suspending below the wire it meant": {true, false, true, SaidSuspendsWireVersion - 1, false},
		"neither":                            {true, false, false, ForksWireVersion, false},
		"running no workspace":               {false, true, false, ForksWireVersion, false},
	} {
		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = c.wire, c.wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = c.runs, true, wsStore
		// AS THE PLANE PASSES THEM: suspending counted only from the sealed wire, and said apart
		// from it at any wire that meant forking.
		reg.ForksWorkspaces, reg.SaidSuspends = c.forks, c.suspends
		reg.SuspendsWorkspaces = c.suspends && c.wire >= SuspendsWireVersion

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("%s: RegisterNode: %v", name, err)
		}

		var caps map[string]workspaceCaps

		if err := a.db.View(ctx, func(tx querier) error {
			var err error
			caps, err = readWorkspaceCaps(ctx, tx)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if got, want := caps[wsHost].suspends, c.runs && c.suspends && c.wire >= SuspendsWireVersion; got != want {
			t.Errorf("%s: recorded suspending %t, want %t", name, got, want)
		}

		if got := caps[wsHost].forks; got != c.want {
			t.Errorf("%s: recorded forking %t, want %t", name, got, c.want)
		}
	}
}
