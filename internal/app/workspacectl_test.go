package app

import (
	"context"
	"errors"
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
	// loseResume loses every resume's answer after the node took it, and loseLaunch
	// every launch's.
	loseResume, loseLaunch bool
	// found and running are what a find answers.
	found, running bool
	// incarnation is the node process registered now, and homes the homes backends it
	// says it attaches.
	incarnation string
	homes       []string
	// goldenAbsent answers every launch as a host that no longer holds the golden.
	goldenAbsent bool
	// launchStopped answers every launch as one that left no VMM and a checkout that
	// may hold a guest's writes.
	launchStopped bool
	// badSuspend answers every suspend stopped, with evidence naming another generation.
	badSuspend bool
	// echoKey answers every suspend stopped, its evidence's record the key it was sent.
	echoKey bool
	// shareFails and fetchFails answer every share and every fetch with a failure.
	shareFails, fetchFails bool
	// deliverFails answers every deliver as one whose answer cannot be told, saying, with
	// tokenUnheld, that the token it carried was not taken.
	deliverFails bool
	// stopUnproved answers every destroy as a stop only requested, its VMM not proved gone.
	stopUnproved bool
	// removal is what a removal on a saved checkout answers (#1039), nil for a VMM stopped
	// on a saved one, and removalFails answers it with no answer at all.
	removal      *nodeapi.WorkspaceResult
	removalFails bool
	// onAsk runs while a command is held by the node, before it is answered.
	onAsk func(nodeapi.CommandKind)
	// echoToken answers every deliver, and every start carrying a token, as a refusal
	// whose text quotes the token it carried: a node or backend that leaks.
	echoToken bool
	// secretsNotReceived answers every command carrying a set as one whose guest runs no
	// receiver, its golden older than the receiver.
	secretsNotReceived bool
	// echoHome refuses every deliver carrying a home, quoting the credential it carried.
	echoHome bool
	// tokenUnheld answers every command carrying a token, a start's or a deliver's, as one
	// whose guest's golden predates the token's receiver (#1191): done, the token not taken.
	tokenUnheld bool
	// tokenUnheldAlways answers every start as token-unsupported, a token or not: a node's
	// word the controller must weigh against what it sent.
	tokenUnheldAlways bool
	// persistUnheld answers every launch and fork as one whose guest's golden predates the
	// persisted directories' links (#1339), whatever it carried: a node's word the controller
	// must weigh against what it sent.
	persistUnheld bool
	// clone is what every ask of what became of a clone answers, nil for an answer that
	// carries none (could-not-tell).
	clone *nodeapi.CloneOutcome
	// probes is what every EFS homes probe answers, nil for every target the probe names
	// reached.
	probes []nodeapi.HomeProbeTarget
	// homeUnsettled is what every destroy and suspend naming a home answers of its settlement
	// (#1316): settled, as a current node's guest does, when empty, unsettled for its reason
	// otherwise; and homeSilent answers nothing of it, as a node that asked nothing.
	homeUnsettled string
	homeSilent    bool
	// suspendAborts answers every suspend aborted, its VMM running on.
	suspendAborts bool
	// hold is what every golden_held answers (#518), nil for an answer that carries none,
	// and heldHangs answers none until its asker gives up.
	hold      *nodeapi.GoldenHold
	heldHangs bool
	// heldLeft is what each hanging poll's deadline left when it was asked, none for a poll
	// asked with no deadline.
	heldLeft []time.Duration
	// captures answers every golden's capture with its builder's evidence, naming captured
	// of the golden's components (#1230); unset, a capture answers no evidence.
	captures bool
	captured *[]string

	// others are hosts besides ctlNode the wire reaches, and wires what each speaks, the
	// newest where it says none; a command whose floor is above it is not delivered.
	// offline are hosts it does not reach.
	others  []string
	wires   map[string]int
	offline map[string]bool
	// wireReads, when set, are what successive reads of ctlNode's target answer, one each,
	// before wires is asked: a process that changes between two reads of one pass.
	wireReads []int

	mu    sync.Mutex
	asked []nodeapi.Command
	// to is the host each command in asked went to.
	to []string
	// floors is the dispatch's MinWire of each command asked, by kind, last asked, and
	// askedFloors each one's, in the order asked.
	floors      map[nodeapi.CommandKind]int
	askedFloors []int
	// askedIncarnations is each command's dispatch fence, in the order asked.
	askedIncarnations []string
}

func (w *scriptedWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if (name != ctlNode && !slices.Contains(w.others, name)) || w.offline[name] {
		return nodeplane.WorkspaceTarget{}, false
	}

	// THE NEWEST WIRE WHERE A TEST SAYS NONE, as the commands' own default is: a process
	// registered here speaks what this build speaks.
	wire, said := w.wires[name]
	if !said {
		wire = nodeapi.Version
	}

	if name == ctlNode && len(w.wireReads) > 0 {
		wire, w.wireReads = w.wireReads[0], w.wireReads[1:]
	}

	return nodeplane.WorkspaceTarget{Node: name, Incarnation: w.incarnation, LedgerEpoch: w.epoch,
		Wire: wire, Provider: config.ProviderFirecracker, Homes: slices.Clone(w.homes)}, true
}

func (w *scriptedWire) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, dispatch nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	w.asked = append(w.asked, nodeapi.Command{Kind: kind, Workspace: &body})
	w.to = append(w.to, node)

	if w.floors == nil {
		w.floors = map[nodeapi.CommandKind]int{}
	}

	w.floors[kind] = dispatch.MinWire
	w.askedFloors = append(w.askedFloors, dispatch.MinWire)
	w.askedIncarnations = append(w.askedIncarnations, dispatch.Incarnation)
	incarnation := w.incarnation

	speaks, said := w.wires[node]
	if !said {
		speaks = nodeapi.Version
	}
	onAsk := w.onAsk
	w.mu.Unlock()

	if onAsk != nil {
		onAsk(kind)
	}

	w.mu.Lock()
	hangs := w.heldHangs && kind == nodeapi.CommandGoldenHeld
	w.mu.Unlock()

	if hangs {
		left := time.Duration(0)
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}

		w.mu.Lock()
		w.heldLeft = append(w.heldLeft, left)
		w.mu.Unlock()

		<-ctx.Done()

		return nodeapi.CommandResult{}, "", ctx.Err()
	}

	if dispatch.MinWire > speaks {
		return nodeapi.CommandResult{Error: "was not delivered: the host is below the command's wire",
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}, "", nil
	}

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}

	if w.echoHome && kind == nodeapi.CommandWorkspaceDeliver {
		for _, d := range body.Deliveries {
			if d.Home != nil && d.Home.EFS != nil {
				return nodeapi.CommandResult{Error: "the tunnel refused " + d.Home.EFS.SecretAccessKey.Reveal() + " and " +
					d.Home.EFS.SessionToken.Reveal(), Workspace: &nodeapi.WorkspaceResult{}}, w.incarnation, nil
			}
		}
	}

	if w.secretsNotReceived && setOf(body.Deliveries) != nil && len(setOf(body.Deliveries).Entries) > 0 {
		res.Workspace.SecretsNotReceived = true
	}

	if w.tokenUnheld && body.Deliveries.Has(nodeapi.DeliveryRepositoryToken) {
		res.Workspace.TokenUnsupported = true
	}

	if w.tokenUnheldAlways && (kind == nodeapi.CommandWorkspaceLaunch || kind == nodeapi.CommandWorkspaceResume ||
		kind == nodeapi.CommandWorkspaceFork) {
		res.Workspace.TokenUnsupported = true
	}

	if w.persistUnheld && (kind == nodeapi.CommandWorkspaceLaunch || kind == nodeapi.CommandWorkspaceFork) {
		res.Workspace.HomePersistUnsupported = true
	}

	if w.unattempted && (kind == nodeapi.CommandGoldenBuild || kind == nodeapi.CommandWorkspaceLaunch ||
		kind == nodeapi.CommandWorkspaceResume || kind == nodeapi.CommandWorkspaceFork) {
		return nodeapi.CommandResult{Error: "no node process took the command",
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}, "", nil
	}

	if (w.loseResume && kind == nodeapi.CommandWorkspaceResume) ||
		(w.loseLaunch && kind == nodeapi.CommandWorkspaceLaunch) {
		return nodeapi.CommandResult{}, "", context.DeadlineExceeded
	}

	if w.launchStopped && kind == nodeapi.CommandWorkspaceLaunch {
		return nodeapi.CommandResult{Error: "the fork was not executing, and was torn down, its checkout kept",
			Workspace: &nodeapi.WorkspaceResult{Stopped: true}}, incarnation, nil
	}

	if w.goldenAbsent && kind == nodeapi.CommandWorkspaceLaunch {
		return nodeapi.CommandResult{Error: "the golden is not on this host",
			Workspace: &nodeapi.WorkspaceResult{NothingStarted: true, Absent: true}}, incarnation, nil
	}

	if w.echoToken && len(body.Deliveries) > 0 && body.Deliveries[0].Token != nil {
		quoted := "the backend said: bad token " + body.Deliveries[0].Token.Reveal()
		if kind == nodeapi.CommandWorkspaceDeliver {
			return nodeapi.CommandResult{Error: quoted}, incarnation, nil
		}

		return nodeapi.CommandResult{Error: quoted, Workspace: &nodeapi.WorkspaceResult{NothingStarted: true}},
			incarnation, nil
	}

	if w.deliverFails && kind == nodeapi.CommandWorkspaceDeliver {
		failed := nodeapi.CommandResult{Error: "whether it took its repository token could not be told"}
		if w.tokenUnheld && body.Deliveries.Has(nodeapi.DeliveryRepositoryToken) {
			failed.Workspace = &nodeapi.WorkspaceResult{TokenUnsupported: true}
		}

		return failed, incarnation, nil
	}

	if (w.shareFails && kind == nodeapi.CommandGoldenShare) || (w.fetchFails && kind == nodeapi.CommandGoldenFetch) {
		return nodeapi.CommandResult{Error: "the store refused"}, incarnation, nil
	}

	if w.badSuspend && kind == nodeapi.CommandWorkspaceSuspend {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
			Stopped: true, Generation: &nodeapi.GenerationEvidence{
				Workspace: body.Workspace, Generation: strings.Repeat("e", 32), Source: body.Compute,
				Fingerprint: "sha256:fp", Record: "r", State: "s", Memory: "m", SystemSnap: "sys", VolumeSnap: "vol",
			},
		}}, incarnation, nil
	}

	switch kind {
	case nodeapi.CommandWorkspaceFind:
		res.Workspace.Found, res.Workspace.Running = w.found, w.running
	case nodeapi.CommandWorkspaceSuspend:
		if w.suspendAborts {
			res.Workspace.Aborted = true

			return nodeapi.CommandResult{Error: "the capture was undone", Workspace: res.Workspace}, incarnation, nil
		}

		res.Workspace.Stopped = true
		if body.Home != nil {
			res.Workspace.HomeSettled, res.Workspace.HomeUnsettled = !w.homeSilent && w.homeUnsettled == "", w.homeUnsettled
		}
		res.Workspace.Generation = &nodeapi.GenerationEvidence{
			Workspace: body.Workspace, Generation: body.Generation, Source: body.Compute,
			Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
			SystemSnap: "system@" + body.Generation, VolumeSnap: "volume@" + body.Generation,
		}

		if w.echoKey && body.GenerationKey != nil {
			res.Workspace.Generation.Record = "sha256:" + body.GenerationKey.Reveal()
		}
	case nodeapi.CommandGoldenCapture:
		if w.captures {
			res.Workspace.Evidence = &nodeapi.SnapshotEvidence{
				Deployment: ctlDeployment, Builder: body.Compute, Scope: body.Scope, Disk: "golden-" + body.Compute + "@g1",
				Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
			}
			res.Workspace.GoldenComponents = w.captured
		}
	case nodeapi.CommandGoldenDisks:
		res.Workspace.Disks = w.disks
	case nodeapi.CommandGoldenReclaim:
		res.Workspace.Reclaimed = body.Builders
	case nodeapi.CommandNodeFingerprint:
		res.Workspace.Fingerprint = "sha256:fp"
	case nodeapi.CommandWorkspaceDestroy:
		res.Workspace.Stopped = !w.stopUnproved
		if body.Home != nil {
			res.Workspace.HomeSettled, res.Workspace.HomeUnsettled = !w.homeSilent && w.homeUnsettled == "", w.homeUnsettled
		}
	case nodeapi.CommandWorkspaceDestroySaved:
		switch {
		case w.removalFails:
			return nodeapi.CommandResult{Error: "the VMM's pid could not be proved"}, incarnation, nil
		case w.removal != nil:
			answer := *w.removal
			res.Workspace = &answer
		default:
			res.Workspace.Stopped = true
		}
	case nodeapi.CommandWorkspaceClone:
		res.Workspace.Clone = w.clone
	case nodeapi.CommandGoldenHeld:
		w.mu.Lock()
		if w.hold != nil {
			hold := *w.hold
			res.Workspace.Hold = &hold
		}
		w.mu.Unlock()
	case nodeapi.CommandHomesProbe:
		res.Workspace.Probes = w.probes

		if w.probes == nil && body.HomeProbe != nil && body.HomeProbe.EFS != nil {
			for _, mt := range body.HomeProbe.EFS.MountTargets {
				res.Workspace.Probes = append(res.Workspace.Probes,
					nodeapi.HomeProbeTarget{Target: mt, Outcome: nodeapi.ProbeReached})
			}
		}
	}

	return res, incarnation, nil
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

func (w *scriptedWire) count(kind nodeapi.CommandKind) int {
	n := 0

	for _, k := range w.kinds() {
		if k == kind {
			n++
		}
	}

	return n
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
func controllerOver(
	t *testing.T, opts ...workspacectl.Option,
) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire) {
	t.Helper()

	return controllerWith(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, opts...)
}

// controllerWith is controllerOver under a configuration the test keeps, and may change.
func controllerWith(
	t *testing.T, cfg *config.WorkspacesConfig, opts ...workspacectl.Option,
) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire) {
	t.Helper()

	ctl, a, wire, _, _ := controllerOnLedger(t, cfg, opts...)

	return ctl, a, wire
}

// controllerOnLedger is controllerWith, and the ledger's handle and directory, for a test
// that takes the controller's claim and stages a successor's.
func controllerOnLedger(
	t *testing.T, cfg *config.WorkspacesConfig, opts ...workspacectl.Option,
) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *state.DB, string) {
	t.Helper()

	dir := ledgertest.Dir(t)

	db, err := state.Open(t.Context(), dir)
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
		WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	// THE SCRIPTED HOST FINDS EVERY VMM IT IS ASKED ABOUT, AND RUNNING, unless a test
	// says otherwise: a host that answered "absent" by default would make every
	// test of a running workspace a test of the absence grace.
	wire := &scriptedWire{epoch: epoch, incarnation: "inc-1", found: true, running: true}

	ctl, err := workspacectl.New(a, wire, cfg, ctlDeployment, nil, append([]workspacectl.Option{workspacectl.WithInterval(time.Hour, time.Nanosecond),
		workspacectl.WithWriteAccess(grantedAccess{}), workspacectl.WithGenerationKeys(fixedGenerationKeys{})}, opts...)...)
	if err != nil {
		t.Fatalf("workspacectl.New: %v", err)
	}

	return ctl, a, wire, db, dir
}

// sealable gives a's ledger a sealing key, as a deployment that suspends has (#514): a
// suspend is refused on a ledger with none.
func sealable(t *testing.T, a *alloc.Allocator) {
	t.Helper()

	if _, _, _, err := MintSealingKey(t.Context(), a, t.TempDir(), kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}
}

// THE RECLAIM SWEEP REMOVES ONLY WHAT THIS DEPLOYMENT OWNS AND ITS LEDGER NAMES NO
// BUILDER OF: a family another deployment owns, or whose owner cannot be read, is
// left alone, and so is one a golden in the ledger still names.
func TestTheReclaimSweepRemovesOnlyFamiliesNothingHereNames(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerOver(t)

	named, _, err := a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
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
	clock := newTestClock()

	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
	ws := runningWorkspace(t, ctl, a)

	before := len(wire.kinds())

	// TEN PASSES, EACH PAST THE FIND INTERVAL AND THE ABSENCE GRACE, over a host that
	// finds the VMM every time it is asked.
	for range 10 {
		clock.advance(3 * time.Minute)

		if err := ctl.Pass(ctx); err != nil {
			t.Fatalf("a pass over a running workspace failed: %v", err)
		}
	}

	if n := wire.count(nodeapi.CommandWorkspaceFind); n < 10 {
		t.Fatalf("over ten passes past the find interval the host was asked about the VMM %d times, want 10", n)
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
	ctl, a, wire := controllerOver(t)
	wire.unattempted = true

	_, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	// THE FIRST ATTEMPT, never acted on: asked, recorded launching, and back to placed.
	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if n := wire.count(nodeapi.CommandGoldenBuild); n != 1 {
		t.Fatalf("the first pass sent %d golden builds, want 1", n)
	}

	placed, err := a.WorkspaceCompute(ctx, b.ID)
	if err != nil || placed.Phase != workspace.PhasePlaced {
		t.Fatalf("a first attempt nothing acted on left the builder %s (%v), want placed", placed.Phase, err)
	}

	if placed.Epoch <= b.Epoch {
		t.Fatalf("the builder is at epoch %d after an attempt, the same as before it (%d): the attempt "+
			"was never recorded launching", placed.Epoch, b.Epoch)
	}

	// AN ATTEMPT WHOSE ANSWER WAS LOST, as the ledger records one handed to inc-1.
	if _, err := a.MarkComputeLaunching(ctx, b.ID, placed.Epoch, "inc-1"); err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if n := wire.count(nodeapi.CommandGoldenBuild); n != 2 {
		t.Fatalf("after the retry %d golden builds were sent, want 2", n)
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

// runningWorkspace builds and publishes a golden through the controller and starts a
// workspace from it, as an owner would, and returns it running.
func runningWorkspace(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator) workspace.Workspace {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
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
			t.Logf("a pass reported: %v", err)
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
			t.Logf("a pass reported: %v", err)
		}
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s (%v) after three passes, want running", got.State, err)
	}

	return ws
}

// A RESUME IS NEVER SENT TWICE. One whose answer was lost may have begun loading its
// generation, which runs at most once, so the host is asked only whether the VMM
// runs: executing, the resume ran; not, it is stopped on proof and the workspace
// needs recovery, the generation used.
func TestAResumeWhoseAnswerWasLostIsNeverSentAgain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		found, running bool
		want           workspace.State
	}{
		{"its VMM runs", true, true, workspace.StateRunning},
		{"its VMM was found stopped", true, false, workspace.StateNeedsRecovery},
		{"its VMM is not there", false, false, workspace.StateNeedsRecovery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)

			if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			for range 3 {
				if err := ctl.Pass(ctx); err != nil {
					t.Fatalf("a pass failed: %v", err)
				}
			}

			if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
				t.Fatalf("the workspace is %s (%v) after a suspend, want suspended", got.State, err)
			}

			wire.loseResume = true

			if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
				t.Fatalf("request a resume: %v", err)
			}

			if err := ctl.Pass(ctx); err == nil {
				t.Logf("the pass whose resume answer was lost reported nothing")
			}

			wire.loseResume, wire.found, wire.running = false, tc.found, tc.running

			for range 4 {
				if err := ctl.Pass(ctx); err != nil {
					t.Fatalf("a pass after the lost answer failed: %v", err)
				}
			}

			if n := wire.count(nodeapi.CommandWorkspaceResume); n != 1 {
				t.Fatalf("the resume was sent %d times, want exactly once", n)
			}

			got, err := a.Workspace(ctx, ws.ID)
			if err != nil {
				t.Fatalf("Workspace: %v", err)
			}

			if got.State != tc.want {
				t.Fatalf("the workspace is %s after a lost resume answer when %s, want %s",
					got.State, tc.name, tc.want)
			}

			gens, err := a.Generations(ctx, ws.ID)
			if err != nil {
				t.Fatalf("Generations: %v", err)
			}

			for idx := range gens {
				if gens[idx].State == workspace.GenerationEligible {
					t.Fatalf("generation %s is eligible again after a resume that may have loaded it",
						gens[idx].ID)
				}
			}
		})
	}
}

// testClock is a clock a test moves.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock { return &testClock{at: time.Now()} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// A HOST THAT NO LONGER HOLDS A GOLDEN IS RECORDED SO when a restore there proves
// nothing started for that reason, so no later create of an unshared golden goes
// where it cannot start.
func TestALaunchOnAHostWithoutTheGoldenRecordsItsCopyGone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	wire.goldenAbsent = true

	again, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "second", GoldenID: ws.GoldenID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	copies, err := a.GoldenCopies(ctx, ws.GoldenID)
	if err != nil {
		t.Fatalf("GoldenCopies: %v", err)
	}

	if copies[ctlNode] != workspace.CopyRemoved {
		t.Fatalf("after a restore the host answered it held no golden for, its copy is %q, want removed",
			copies[ctlNode])
	}

	if got, err := a.Workspace(ctx, again.ID); err != nil || got.State == workspace.StateRunning {
		t.Fatalf("a create whose restore proved nothing started is %s (%v)", got.State, err)
	}
}

// A SUSPEND WHOSE EVIDENCE THE LEDGER REFUSES, ON A VMM THE NODE PROVED STOPPED, is
// released on that proof and leaves the workspace needing recovery, never a charge
// held forever for a VMM that is not there.
func TestARefusedSuspendOnAStoppedVMMIsReleased(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	wire.badSuspend = true

	sealable(t, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	cmp, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if cmp.Phase.Charged() {
		t.Fatalf("the VMM the node proved stopped is still charged, %s", cmp.Phase)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateNeedsRecovery {
		t.Fatalf("a suspend whose evidence was refused left the workspace %s (%v), want needs_recovery",
			got.State, err)
	}
}

// A GOLDEN NO STORE SHARES, LOST FROM ITS ONE HOST, REFUSES EVERY CREATE ALREADY PLACED
// THERE, never holds one on a fetch that cannot happen: each is handed to the host,
// which answers that it holds no golden, and each is refused on that proof.
func TestEveryCreateOfALostUnsharedGoldenIsRefused(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	wire.shareFails = true
	ws := runningWorkspace(t, ctl, a)

	if g, err := a.Golden(ctx, ws.GoldenID); err != nil || g.Shared {
		t.Fatalf("the golden is shared %v (%v); this test needs one its store does not share", g.Shared, err)
	}

	var placed []workspace.Workspace

	for _, name := range []string{"second", "third"} {
		w, err := ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: ws.GoldenID, By: "test",
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		placed = append(placed, w)
	}

	wire.goldenAbsent, wire.fetchFails = true, true

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	for _, w := range placed {
		got, err := a.Workspace(ctx, w.ID)
		if err != nil {
			t.Fatalf("Workspace: %v", err)
		}

		if got.State == workspace.StateCreating || got.State == workspace.StateRunning {
			t.Fatalf("a create of a golden its only host lost is %s, want refused", got.State)
		}
	}

	if n := wire.count(nodeapi.CommandGoldenFetch); n != 0 {
		t.Fatalf("a golden no store shares was fetched %d times", n)
	}
}

// A WORKSPACE IS RECORDED WITH ITS NETWORK AND LAUNCHED WITH IT (#976): one whose request
// names none gets the configured one, which every launch command carries; one that asks
// for more than the configured one, by an entry or a preview port, is refused before
// anything is recorded.
func TestAWorkspaceIsCreatedWithinTheConfiguredNetworkAndLaunchedWithIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	recorded, err := workspace.ParseNetwork(ws.Network)
	if err != nil || len(recorded.Allow) != 0 || len(recorded.PreviewPorts) != 0 {
		t.Fatalf("a workspace naming no network was recorded with %+v (%v), want the configured empty list",
			recorded, err)
	}

	wire.mu.Lock()
	var launches []nodeapi.WorkspaceCommand
	for _, c := range wire.asked {
		if c.Kind == nodeapi.CommandWorkspaceLaunch {
			launches = append(launches, *c.Workspace)
		}
	}
	wire.mu.Unlock()

	if len(launches) == 0 {
		t.Fatal("the workspace was never launched")
	}

	for _, l := range launches {
		if l.Network == nil || l.Network.Allow == nil || len(l.Network.Allow) != 0 {
			t.Errorf("a launch carried network %+v, want the recorded empty list", l.Network)
		}
	}

	before, err := a.OpenWorkspaces(ctx)
	if err != nil {
		t.Fatalf("OpenWorkspaces: %v", err)
	}

	for name, network := range map[string]workspace.Network{
		"an entry outside it": {Allow: []string{"example.com"}},
		"a port outside it":   {PreviewPorts: []uint16{8080}},
	} {
		_, err := ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "wider", GoldenID: ws.GoldenID,
			By: "test", Network: &network,
		})
		if !errors.Is(err, alloc.ErrWorkspaceRefused) {
			t.Errorf("%s: Create = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if after, err := a.OpenWorkspaces(ctx); err != nil || len(after) != len(before) {
		t.Errorf("a refused create recorded a workspace: %d open, was %d (%v)", len(after), len(before), err)
	}
}

// A NARROWED CONFIGURATION REACHES EVERY VMM STARTED AFTER IT (#976): a start the
// configuration no longer covers is ended rather than sent or left waiting (refused when
// no host was asked, stopped on the host's proof when a launch whose answer was lost may
// have started it), a workspace already running is left as it is, and no fork of one
// is recorded.
func TestANarrowedNetworkReachesEveryLaterLaunchAndFork(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}}}
	ctl, a, wire := controllerWith(t, cfg)
	running := runningWorkspace(t, ctl, a)

	create := func(name string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: running.GoldenID,
			By: "test",
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		return ws
	}

	// A START WHOSE LAUNCH WAS SENT AND ITS ANSWER LOST: launching, and possibly running.
	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	sent := create("sent")

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if c, err := a.WorkspaceCompute(ctx, sent.CurrentCompute); err != nil || c.Phase != workspace.PhaseLaunching {
		t.Fatalf("the start whose answer was lost is %s (%v), want launching", c.Phase, err)
	}

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.mu.Unlock()

	waiting := create("waiting")
	launchesBefore := wire.count(nodeapi.CommandWorkspaceLaunch)

	cfg.Network.Egress.Allow = []string{}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != launchesBefore {
		t.Errorf("a workspace the narrowed configuration no longer covers was launched %d times", n-launchesBefore)
	}

	if c, err := a.WorkspaceCompute(ctx, waiting.CurrentCompute); err != nil || c.Phase != workspace.PhaseRefused {
		t.Errorf("the start no host was asked for is %s (%v), want refused", c.Phase, err)
	}

	destroyed := false

	wire.mu.Lock()
	for _, c := range wire.asked {
		if c.Kind == nodeapi.CommandWorkspaceDestroy && c.Workspace.Compute == sent.CurrentCompute {
			destroyed = true
		}
	}
	wire.mu.Unlock()

	if c, err := a.WorkspaceCompute(ctx, sent.CurrentCompute); err != nil || !destroyed ||
		c.Phase != workspace.PhaseGone || c.GoneProof != workspace.ProofTeardownStopped {
		t.Errorf("the start whose answer was lost is %s on %q (%v, destroy asked %t), want stopped on the "+
			"host's proof", c.Phase, c.GoneProof, err, destroyed)
	}

	if got, err := a.Workspace(ctx, running.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("the running workspace is %s (%v), want left running", got.State, err)
	}

	if _, err := ctl.Fork(ctx, running.ID, "wider", "", "test"); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "wider than server.workspaces.network") {
		t.Errorf("a fork of a workspace wider than the configuration = %v, want it refused", err)
	}
}

// A CONTROLLER WITH NO CONFIGURATION SETTLES WHAT IS OUTSTANDING AND STARTS NOTHING: with
// server.workspaces removed, a start still placed is ended, never sent, and nothing
// panics on the configuration's absence.
func TestAControllerWithNoConfigurationStartsNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	running := runningWorkspace(t, ctl, a)

	waiting, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "waiting", GoldenID: running.GoldenID,
		By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	unconfigured, err := workspacectl.New(a, wire, nil, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(grantedAccess{}))
	if err != nil {
		t.Fatalf("workspacectl.New with no configuration: %v", err)
	}

	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	for range 3 {
		if err := unconfigured.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != launches {
		t.Errorf("a controller with no configuration sent %d launches", n-launches)
	}

	if c, err := a.WorkspaceCompute(ctx, waiting.CurrentCompute); err != nil || c.Phase != workspace.PhaseRefused {
		t.Errorf("the start no host was asked for is %s (%v), want refused", c.Phase, err)
	}
}

// A RESUME THE CONFIGURATION NO LONGER ALLOWS IS NEVER BEGUN: the generation stays
// eligible, since claiming it would spend a suspension no command was ever sent for,
// and the resume goes ahead once the configuration covers the workspace again.
func TestAResumeTheConfigurationNoLongerAllowsWaitsWithItsGenerationEligible(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}}}
	ctl, a, wire := controllerWith(t, cfg)
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Fatalf("a pass failed: %v", err)
		}
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v) after a suspend, want suspended", got.State, err)
	}

	cfg.Network.Egress.Allow = []string{}

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("a resume the configuration refuses left the workspace %s (%v), want suspended", got.State, err)
	}

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationEligible {
		t.Fatalf("the generation is %+v (%v), want one, still eligible", gens, err)
	}

	cfg.Network.Egress.Allow = []string{"example.com"}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	if n := wire.count(nodeapi.CommandWorkspaceResume); n != 1 {
		t.Errorf("once the configuration covered the workspace again the resume was sent %d times, want once", n)
	}
}

// A START WHOSE ANSWER WAS LOST, AND WHICH THEN LEFT NO VMM AND A CHECKOUT THAT MAY HOLD
// A GUEST'S WRITES, IS RECOVERED BY A PERSON, NEVER DESTROYED (#976): its compute is
// gone on the node's proof, the workspace needs recovery, and no discard of its
// checkout is ever sent.
func TestAStartThatLeftACheckoutWithDataGoesToRecoveryNeverDestroyed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)

	// A RUNNING WORKSPACE PUBLISHES A GOLDEN AND FINGERPRINTS THE HOST.
	running := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "kept", GoldenID: running.GoldenID,
		By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass whose launch answer was lost reported: %v", err)
	}

	wire.mu.Lock()
	wire.loseLaunch, wire.launchStopped = false, true
	wire.mu.Unlock()

	for range 4 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	if got.State != workspace.StateNeedsRecovery {
		t.Errorf("the workspace is %s, want needs_recovery", got.State)
	}

	if c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || c.Phase != workspace.PhaseGone {
		t.Errorf("its compute is %s (%v), want gone", c.Phase, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDiscard); n != 0 {
		t.Errorf("the checkout of a workspace that may hold data was discarded %d times", n)
	}
}

// A WORKSPACE'S VMM IS STOPPED ONLY BY A PROCESS THAT LETS GO OF ITS CHECKOUT, AND WHOSE
// "GONE" IS A PROOF (#1085): its destroy names VersionWorkspaceStore as its dispatch's
// floor, so a host downgraded under it is never handed one, and the stop waits, charged.
func TestAWorkspacesStopNamesTheCheckoutsWire(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	wire.mu.Lock()
	floor, asked := wire.floors[nodeapi.CommandWorkspaceDestroy]
	wire.mu.Unlock()

	if !asked || floor != nodeapi.VersionWorkspaceStore {
		t.Errorf("the workspace's destroy was asked %t with the floor %d, want %d", asked, floor,
			nodeapi.VersionWorkspaceStore)
	}
}

// A GOLDEN BUILDER'S STOP HAS NO FLOOR: a builder holds no checkout, and is placed on
// hosts below the checkout's wire, so a floor would leave its stop never delivered and
// its compute charged for ever.
func TestAGoldenBuildersStopNamesNoFloor(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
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

	// ITS EVIDENCE RECORDED, THE CONTROLLER STOPS THE BUILDER before it publishes.
	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	wire.mu.Lock()
	floor, asked := wire.floors[nodeapi.CommandWorkspaceDestroy]
	wire.mu.Unlock()

	if !asked || floor != 0 {
		t.Errorf("the builder's destroy was asked %t with the floor %d, want 0", asked, floor)
	}
}

// A CHECKOUT IS DISCARDED BY A HOST OF THE STORE IT IS IN, AND THE DISCARD NAMES IT
// (#1085): the host that last ran the workspace, now registered on another store, would
// answer the volume gone from its own pool while it survives in the one it was made
// in, so a host of that store is asked, at the wire that reads the store's name.
func TestACheckoutIsDiscardedByAHostOfItsStore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	// THE STOP, the discard waiting for a later pass.
	for range 5 {
		if c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err == nil && c.Phase == workspace.PhaseGone {
			break
		}

		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	if c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || c.Phase != workspace.PhaseGone ||
		wire.count(nodeapi.CommandWorkspaceDiscard) != 0 {
		t.Fatalf("after the stop the compute is %s (%v) and %d discards were asked; want it gone and none yet",
			c.Phase, err, wire.count(nodeapi.CommandWorkspaceDiscard))
	}

	// THE HOST THAT RAN IT NOW REGISTERS ANOTHER STORE, and another host is on its own.
	for _, reg := range []alloc.NodeRegistration{
		{Name: ctlNode, GoldenStore: "ceph:moved/pool"},
		{Name: "ctl-other", GoldenStore: ctlStore},
	} {
		reg.Provider, reg.VCPU, reg.Memory = config.ProviderFirecracker, 16, 64*config.GiB
		reg.WireMin, reg.WireMax, reg.WireVersion = nodeapi.MinVersion, nodeapi.Version, nodeapi.Version
		reg.RunsWorkspaces, reg.BuildsGoldens = true, true

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", reg.Name, err)
		}
	}

	// AND A THIRD ON IT TOO, BELOW THE STORE'S WIRE, which sorts first and is never chosen.
	reg := alloc.NodeRegistration{Name: "ctl-older", GoldenStore: ctlStore, Provider: config.ProviderFirecracker,
		VCPU: 16, Memory: 64 * config.GiB, WireMin: nodeapi.MinVersion, WireMax: nodeapi.VersionWorkspaceStore - 1,
		WireVersion: nodeapi.VersionWorkspaceStore - 1, RunsWorkspaces: true, BuildsGoldens: true}
	if _, err := a.RegisterNode(ctx, reg); err != nil {
		t.Fatalf("RegisterNode %s: %v", reg.Name, err)
	}

	wire.mu.Lock()
	wire.others = []string{"ctl-older", "ctl-other"}
	wire.wires = map[string]int{"ctl-older": nodeapi.VersionWorkspaceStore - 1}
	wire.mu.Unlock()

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	wire.mu.Lock()
	var to []string
	var stores []string
	for idx := range wire.asked {
		if c := &wire.asked[idx]; c.Kind == nodeapi.CommandWorkspaceDiscard {
			to, stores = append(to, wire.to[idx]), append(stores, c.Workspace.Store)
		}
	}
	floor := wire.floors[nodeapi.CommandWorkspaceDiscard]
	wire.mu.Unlock()

	if len(to) != 1 || to[0] != "ctl-other" || stores[0] != ctlStore || floor != nodeapi.VersionWorkspaceStore {
		t.Errorf("the discard was asked of %v naming %v at the floor %d, want once of ctl-other naming %s at %d", to,
			stores, floor, ctlStore, nodeapi.VersionWorkspaceStore)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateDestroyed {
		t.Errorf("the workspace is %s (%v), want destroyed", got.State, err)
	}
}

// A WORKSPACE'S START NAMES THE STORE ITS CHECKOUT IS IN (#1085), the one its compute was
// placed on, so a node on another refuses it rather than claim the checkout there.
func TestAWorkspacesStartNamesItsStore(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerOver(t)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	defer wire.mu.Unlock()

	var stores []string

	for idx := range wire.asked {
		if c := &wire.asked[idx]; c.Kind == nodeapi.CommandWorkspaceLaunch {
			stores = append(stores, c.Workspace.Store)
		}
	}

	if len(stores) == 0 || slices.ContainsFunc(stores, func(s string) bool { return s != ctlStore }) {
		t.Errorf("the workspace's starts named the stores %v, want each %s", stores, ctlStore)
	}
}

// passUntil runs the controller's passes until done says so, at most n.
func passUntil(t *testing.T, ctl *workspacectl.Controller, n int, done func() bool) {
	t.Helper()

	for range n {
		if done() {
			return
		}

		if err := ctl.Pass(t.Context()); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}
}

// A DESTROY IS SETTLED WITHOUT A DISCARD ONLY WHERE THE LEDGER PROVES THERE IS NONE TO
// MAKE OR NONE CAN BE, AND NO HOST OF ITS STORE REMAINS TO MAKE IT (#1085): a workspace no
// start of which was handed to a host is discarded by a host of its store while one is
// there, and one whose store an operator acknowledged lost once its host was
// decommissioned ends store_lost, never destroyed, without a discard.
func TestADestroyIsSettledWithoutADiscardOnTheLedgersProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	running := runningWorkspace(t, ctl, a)

	// NEVER STARTED, created and destroyed before any pass handed its start over, while
	// its host is on its store: that host discards.
	never, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "never", GoldenID: running.GoldenID,
		By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := ctl.Request(ctx, never.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	destroyed := func(id string) func() bool {
		return func() bool {
			ws, err := a.Workspace(ctx, id)

			return err == nil && ws.State == workspace.StateDestroyed
		}
	}

	passUntil(t, ctl, 6, destroyed(never.ID))

	if got, err := a.Workspace(ctx, never.ID); err != nil || got.DestroyProof != workspace.DestroyDiscarded {
		t.Errorf("the never-started workspace is %s on %q (%v), want destroyed on its host's discard", got.State,
			got.DestroyProof, err)
	}

	discards := wire.count(nodeapi.CommandWorkspaceDiscard)
	if discards != 1 {
		t.Errorf("a discard was asked %d times of the host of a never-started workspace's store, want once", discards)
	}

	// STORE LOST: the running one's compute stopped, its host decommissioned, and its
	// store acknowledged lost.
	if err := ctl.Request(ctx, running.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	passUntil(t, ctl, 6, func() bool {
		c, err := a.WorkspaceCompute(ctx, running.CurrentCompute)

		return err == nil && c.Phase == workspace.PhaseGone
	})

	if _, err := a.Decommission(ctx, alloc.DecommissionRequest{Node: ctlNode, Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}

	if _, err := a.AcknowledgeLostStore(ctx, ctlStore, "operator ops", "the host burned"); err != nil {
		t.Fatalf("AcknowledgeLostStore: %v", err)
	}

	passUntil(t, ctl, 6, destroyed(running.ID))

	got, err := a.Workspace(ctx, running.ID)
	if err != nil || got.ShownState() != workspace.StoreLostState {
		t.Errorf("the workspace on a lost store is shown %s on %q (%v), want store_lost", got.ShownState(),
			got.DestroyProof, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDiscard) - discards; n != 0 {
		t.Errorf("a discard was asked %d times of a store acknowledged lost", n)
	}
}

// A CHECKOUT'S DISCARD GOES TO ANOTHER HOST OF ITS STORE WHEN THE LAST ONE IS OUT OF
// CONTACT (#1085): once its VMM is proved gone any host of the store discards it, and
// waiting on one that may never come back would leave the workspace destroying.
func TestACheckoutIsDiscardedPastALastHostOutOfContact(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	passUntil(t, ctl, 6, func() bool {
		c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)

		return err == nil && c.Phase == workspace.PhaseGone
	})

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: "ctl-other", GoldenStore: ctlStore, Provider: config.ProviderFirecracker, VCPU: 16,
		Memory: 64 * config.GiB, WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version,
		WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
	}); err != nil {
		t.Fatalf("RegisterNode ctl-other: %v", err)
	}

	wire.mu.Lock()
	wire.others = []string{"ctl-other"}
	wire.offline = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	passUntil(t, ctl, 3, func() bool {
		got, err := a.Workspace(ctx, ws.ID)

		return err == nil && got.State == workspace.StateDestroyed
	})

	wire.mu.Lock()
	var to []string
	for idx := range wire.asked {
		if wire.asked[idx].Kind == nodeapi.CommandWorkspaceDiscard {
			to = append(to, wire.to[idx])
		}
	}
	wire.mu.Unlock()

	if len(to) != 1 || to[0] != "ctl-other" {
		t.Errorf("the discard was asked of %v, want ctl-other, its last host being out of contact", to)
	}
}

// A CHECKOUT'S DISCARD GOES TO A DRAINED HOST OF ITS STORE WHEN NO OTHER CAN TAKE IT: a
// drain refuses new work, not the end of old, and the removal would otherwise wait on a
// last host out of contact.
func TestACheckoutIsDiscardedByADrainedHostOfItsStore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	passUntil(t, ctl, 6, func() bool {
		c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)

		return err == nil && c.Phase == workspace.PhaseGone
	})

	reg := alloc.NodeRegistration{
		Name: "ctl-drained", GoldenStore: ctlStore, Provider: config.ProviderFirecracker, VCPU: 16,
		Memory: 64 * config.GiB, WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
		RunsWorkspaces: true, BuildsGoldens: true, Incarnation: "drained-1",
	}

	epoch, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode ctl-drained: %v", err)
	}

	if err := a.NodeDraining(ctx, reg.Name, epoch, reg.Incarnation); err != nil {
		t.Fatalf("NodeDraining: %v", err)
	}

	wire.mu.Lock()
	wire.others = []string{"ctl-drained"}
	wire.offline = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	passUntil(t, ctl, 3, func() bool {
		got, err := a.Workspace(ctx, ws.ID)

		return err == nil && got.State == workspace.StateDestroyed
	})

	wire.mu.Lock()
	var to []string
	for idx := range wire.asked {
		if wire.asked[idx].Kind == nodeapi.CommandWorkspaceDiscard {
			to = append(to, wire.to[idx])
		}
	}
	wire.mu.Unlock()

	if len(to) != 1 || to[0] != "ctl-drained" {
		t.Errorf("the discard was asked of %v, want the drained host of its store", to)
	}
}

// setOf is the set deliveries carry, nil for none.
func setOf(deliveries nodeapi.WorkspaceDeliveries) *nodeapi.SecretSet {
	for _, d := range deliveries {
		if d.Kind == nodeapi.DeliveryWorkspaceSecrets {
			return d.Secrets
		}
	}

	return nil
}
