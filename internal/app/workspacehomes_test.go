package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// fakeHomes makes an EFS home for every workspace, numbering each one it made, or
// answers err.
type fakeHomes struct {
	mu    sync.Mutex
	made  int
	err   error
	renew time.Duration
	clock *tokenClock
	// probe is what Probe answers, nil for none, probeErr its failure, and probes how many
	// times it was asked.
	probe    *nodeapi.HomeProbe
	probeErr error
	probes   int
}

func (f *fakeHomes) Probe(context.Context) (*nodeapi.HomeProbe, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.probes++

	if f.probeErr != nil {
		return nil, f.probeErr
	}

	if f.probe == nil {
		return nil, nil
	}

	p := *f.probe

	return &p, nil
}

func (f *fakeHomes) Backend() string { return config.HomesEFS }

func (f *fakeHomes) RenewAfter() time.Duration { return f.renew }

func (f *fakeHomes) Current(context.Context, nodeapi.HomeDelivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.err
}

func (f *fakeHomes) Named(_ context.Context, ws workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	return nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		EFS: &nodeapi.EFSHomeDelivery{FileSystem: "fs-0123456789abcdef0", Region: "us-west-2",
			AccessPoint: "fsap-0123456789abcdef0"}}, ws.ID != "", nil
}

func (f *fakeHomes) Home(_ context.Context, _ workspace.Workspace, _ workspace.Compute) (nodeapi.HomeDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return nodeapi.HomeDelivery{}, f.err
	}

	f.made++

	return nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
			MountTargets:   []string{"10.2.1.10"}, UID: 1000000001, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: nodeapi.NewCredential(fmt.Sprintf("home-secret-%d-padding", f.made)),
			SessionToken:    nodeapi.NewCredential(fmt.Sprintf("home-token-%d-padding", f.made)),
			ExpiresAt:       f.clock.now().Add(time.Hour),
		}}, nil
}

func (f *fakeHomes) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.err = err
}

// homesSent is the home each command of kind carried, in order, and none for a command
// that carried none (a deliver carrying a token alone).
func (w *scriptedWire) homesSent(kind nodeapi.CommandKind) []*nodeapi.HomeDelivery {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []*nodeapi.HomeDelivery

	for idx := range w.asked {
		c := &w.asked[idx]
		if c.Kind != kind {
			continue
		}

		for _, d := range c.Workspace.Deliveries {
			if d.Kind == nodeapi.DeliveryHome {
				out = append(out, d.Home)
			}
		}
	}

	return out
}

func homesController(t *testing.T, renew time.Duration) (*workspacectl.Controller, *scriptedWire, *fakeHomes,
	*tokenClock, *alloc.Allocator,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &fakeHomes{renew: renew, clock: clock}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	// THE NODE SPEAKS THE WORKSPACES' WIRE, above the homes' and the one a sealed suspend is
	// sent at, AND SAYS IT ATTACHES EFS HOMES.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: alloc.WorkspaceWireVersion}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	return ctl, wire, homes, clock, a
}

// createdWorkspace builds and publishes a golden through the controller and asks for a
// workspace from it, without waiting for it to run.
func createdWorkspace(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, name string) workspace.Workspace {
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

	passes(t, ctl, 3)

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: g.ID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	return ws
}

// A WORKSPACE STARTS WITH ITS OWNER'S HOME (#513), made when its start is made; and an
// EFS home's credential is made again and delivered, alone, once its renewal point has
// passed, and not before.
func TestAStartCarriesItsHomeAndARenewalCarriesItAgain(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := homesController(t, 30*time.Minute)
	runningWorkspace(t, ctl, a)

	launched := wire.homesSent(nodeapi.CommandWorkspaceLaunch)
	if len(launched) != 1 || launched[0] == nil || launched[0].EFS == nil {
		t.Fatalf("the launch carried homes %v, want one EFS home", launched)
	}

	passes(t, ctl, 2)

	if got := wire.homesSent(nodeapi.CommandWorkspaceDeliver); len(got) != 0 {
		t.Fatalf("a home was delivered again %d times before its renewal point", len(got))
	}

	clock.advance(31 * time.Minute)
	passes(t, ctl, 1)

	renewed := wire.homesSent(nodeapi.CommandWorkspaceDeliver)
	if len(renewed) != 1 || renewed[0] == nil || renewed[0].EFS.SecretAccessKey.Reveal() == launched[0].EFS.SecretAccessKey.Reveal() {
		t.Fatalf("past its renewal point, a deliver carried %v, want one freshly made home", renewed)
	}

	// THE HOME ALONE, ON A COMMAND ONLY A NODE AT THE HOMES' WIRE IS SENT.
	wire.mu.Lock()
	for idx, c := range wire.asked {
		if c.Kind != nodeapi.CommandWorkspaceDeliver || !c.Workspace.Deliveries.Has(nodeapi.DeliveryHome) {
			continue
		}

		if len(c.Workspace.Deliveries) != 1 || wire.askedFloors[idx] != nodeapi.VersionHomes {
			t.Errorf("the renewal carried %v with floor %d, want the home alone at %d", c.Workspace.Deliveries.Kinds(),
				wire.askedFloors[idx], nodeapi.VersionHomes)
		}
	}
	wire.mu.Unlock()

	if homes.made != 2 {
		t.Errorf("%d homes made, want the start's and the renewal's", homes.made)
	}
}

// A NODE WHOSE PROCESS CHANGED HOLDS NO CREDENTIAL, since it kept it in memory only, so
// its running workspace's home is delivered again at once, before its renewal point.
func TestANewNodeProcessIsDeliveredTheHomeAgainAtOnce(t *testing.T) {
	t.Parallel()

	ctl, wire, _, _, a := homesController(t, 30*time.Minute)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.incarnation = "inc-2"
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := wire.homesSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 {
		t.Fatalf("a node's new process was delivered %d homes, want one at once", len(got))
	}

	// FENCED TO THE PROCESS IT WAS MADE FOR.
	wire.mu.Lock()
	for idx, c := range wire.asked {
		if c.Kind == nodeapi.CommandWorkspaceDeliver && c.Workspace.Deliveries.Has(nodeapi.DeliveryHome) &&
			wire.askedIncarnations[idx] != "inc-2" {
			t.Errorf("the renewal was fenced to %q, want inc-2, the process it was made for", wire.askedIncarnations[idx])
		}
	}
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := wire.homesSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 {
		t.Errorf("the new process was delivered %d homes, want one and no more until its renewal point", len(got))
	}
}

// A HOME THAT NEVER LAPSES IS NEVER DELIVERED AGAIN.
func TestAHomeThatNeverLapsesIsNotRenewed(t *testing.T) {
	t.Parallel()

	ctl, wire, _, clock, a := homesController(t, 0)
	runningWorkspace(t, ctl, a)

	clock.advance(3 * time.Hour)
	passes(t, ctl, 2)

	if got := wire.homesSent(nodeapi.CommandWorkspaceDeliver); len(got) != 0 {
		t.Errorf("a home that never lapses was delivered again %d times", len(got))
	}
}

// A HOME THAT CANNOT BE MADE NOW HOLDS THE START, sending nothing; one that can never be
// made ends it, recorded with why; and a start is never sent without its home.
func TestAStartWaitsForItsHomeOrEndsWithoutOne(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := homesController(t, 30*time.Minute)
	homes.fail(errors.New("efs did not answer"))

	ws := createdWorkspace(t, ctl, a, "later")

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("a start whose home could not be made sent %d launches", n)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Fatalf("a start waiting for its home left the workspace %s (%v), want still creating", got.State, err)
	}

	homes.fail(fmt.Errorf("%w: the fake refused it", workspacectl.ErrHomeRefused))
	clock.advance(time.Hour)
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("a start whose home was refused sent %d launches", n)
	}

	cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "cannot be given its owner's home") ||
		!strings.Contains(cmp.Detail, "the fake refused it") {
		t.Errorf("the start's compute is %s (%q), want refused, naming its home", cmp.Phase, cmp.Detail)
	}
}

// A NODE THAT NO LONGER SAYS IT ATTACHES THE BACKEND IS SENT NO HOME: a start placed on it
// waits, and a running workspace's renewal is not minted or sent.
func TestANodeThatNoLongerAttachesTheBackendIsSentNoHome(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := homesController(t, 30*time.Minute)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.homes = nil
	wire.mu.Unlock()

	made := homes.made

	clock.advance(31 * time.Minute)
	passes(t, ctl, 2)

	if got := wire.homesSent(nodeapi.CommandWorkspaceDeliver); len(got) != 0 || homes.made != made {
		t.Fatalf("a node that no longer attaches efs was delivered %d homes, %d made", len(got), homes.made-made)
	}

	ws := createdWorkspace(t, ctl, a, "later")
	passes(t, ctl, 2)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 1 {
		t.Fatalf("%d launches sent, want only the first workspace's", n)
	}

	cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhasePlaced {
		t.Errorf("a start on a node that no longer attaches efs is %s (%q), want placed and waiting", cmp.Phase,
			cmp.Detail)
	}

	// SAID AGAIN, the start goes on with its home.
	wire.mu.Lock()
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	passes(t, ctl, 2)

	if got := wire.homesSent(nodeapi.CommandWorkspaceLaunch); len(got) != 2 {
		t.Errorf("%d launches carried a home once the node attached efs again, want the waiting one too", len(got))
	}
}

// A RENEWAL'S REFUSAL IS SCRUBBED OF THE CREDENTIAL IT CARRIED, whatever the node quoted.
func TestARenewalsRefusalQuotesNoCredential(t *testing.T) {
	t.Parallel()

	ctl, wire, _, clock, a := homesController(t, 30*time.Minute)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.echoHome = true
	wire.mu.Unlock()

	clock.advance(31 * time.Minute)

	err := ctl.Pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "deliver the home again: the node refused it") {
		t.Fatalf("a renewal the node refused = %v", err)
	}

	if strings.Contains(err.Error(), "home-secret-") || strings.Contains(err.Error(), "home-token-") {
		t.Errorf("the refusal quotes the credential: %v", err)
	}
}

// A DEPLOYMENT WHOSE HOMES NOTHING HERE MAKES HOLDS EVERY START: a workspace never starts
// without its home.
func TestAStartWaitsWhenNothingMakesItsHome(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerWith(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		Homes:   &config.HomesConfig{Backend: config.HomesCephFS}})

	ws := createdWorkspace(t, ctl, a, "later")
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches sent with nothing to make their home", n)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Errorf("the workspace is %s (%v), want still creating", got.State, err)
	}
}

// A START CARRIES ITS WORKSPACE'S NAME, AND A DESTROY NAMES THE HOME ITS NODE LETS GO OF,
// with no credential, each to a process at the homes' wire.
func TestAStartNamesItsWorkspaceAndADestroyNamesItsHome(t *testing.T) {
	t.Parallel()

	ctl, wire, _, _, a := homesController(t, 30*time.Minute)
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	var launch *nodeapi.WorkspaceCommand
	for idx := range wire.asked {
		if wire.asked[idx].Kind == nodeapi.CommandWorkspaceLaunch {
			launch = wire.asked[idx].Workspace
		}
	}
	wire.mu.Unlock()

	if launch == nil || launch.Name != ws.Name || ws.Name == "" {
		t.Fatalf("the launch named %+v, want the workspace's name %q", launch, ws.Name)
	}

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("Request destroy: %v", err)
	}

	passes(t, ctl, 3)

	wire.mu.Lock()
	defer wire.mu.Unlock()

	found := false

	for idx := range wire.asked {
		c := wire.asked[idx]
		if c.Kind != nodeapi.CommandWorkspaceDestroy || c.Workspace.Compute != ws.CurrentCompute {
			continue
		}

		found = true

		if c.Workspace.Home == nil || c.Workspace.Home.CheckNamed() != nil {
			t.Errorf("the destroy named home %+v, want one naming no credential", c.Workspace.Home)
		}

		// A HINT, WHICH RAISES NOTHING: a node below the homes' wire never attached one.
		if wire.askedFloors[idx] >= nodeapi.VersionHomes {
			t.Errorf("the destroy naming a home went with floor %d, which would hold it from an older node",
				wire.askedFloors[idx])
		}
	}

	if !found {
		t.Fatal("no destroy of the workspace's VMM was asked")
	}
}

// A REMOVAL WITHOUT DISCARD NAMES THE HOME ITS NODE LETS GO OF, as a destroy does: its node
// answers it stopped and the compute is released on that, so a node whose record of the
// home was lost lets go of the one named.
func TestAGuardedRemovalNamesItsHome(t *testing.T) {
	t.Parallel()

	ctl, wire, _, _, a := homesController(t, 30*time.Minute)
	ws := runningWorkspace(t, ctl, a)

	if err := a.RequestRemoval(t.Context(), ws.ID, ws.Owner, true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	passes(t, ctl, 2)

	wire.mu.Lock()
	defer wire.mu.Unlock()

	found := false

	for idx := range wire.asked {
		c := wire.asked[idx]
		if c.Kind != nodeapi.CommandWorkspaceDestroySaved || c.Workspace.Compute != ws.CurrentCompute {
			continue
		}

		found = true

		switch {
		case c.Workspace.Home == nil:
			t.Error("the removal named no home")
		case c.Workspace.Home.CheckNamed() != nil:
			t.Errorf("the removal named home %+v (%v), want one naming no credential", c.Workspace.Home,
				c.Workspace.Home.CheckNamed())
		}
	}

	if !found {
		t.Fatal("no removal of the workspace's VMM was asked")
	}
}

// A RESUME WHOSE HOME IS REFUSED WAITS, holding its generation, and goes on once its home
// can be made: ending it would leave the generation claimed by a start that never ran.
func TestAResumeWhoseHomeIsRefusedWaitsAndKeepsItsGeneration(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := homesController(t, 30*time.Minute)
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v), want suspended", got.State, err)
	}

	homes.fail(fmt.Errorf("%w: the fake refused it", workspacectl.ErrHomeRefused))

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceResume); n != 0 {
		t.Fatalf("a resume whose home was refused sent %d resumes", n)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State == workspace.StateNeedsRecovery ||
		got.State.Terminal() {
		t.Fatalf("a resume whose home was refused left the workspace %s (%v), want it waiting", got.State, err)
	}

	homes.fail(nil)
	clock.advance(time.Hour)
	passes(t, ctl, 3)

	if got := wire.homesSent(nodeapi.CommandWorkspaceResume); len(got) != 1 {
		t.Fatalf("once its home could be made, %d resumes carried one, want the one", len(got))
	}
}

// A HOME MADE FOR A START THAT WAS NOT ATTEMPTED IS SENT AGAIN ONLY WHILE WHAT IT WAS MADE
// ON STILL HOLDS: once the backend says it no longer does, the start waits and sends nothing.
func TestAnUnattemptedStartsHomeIsSentAgainOnlyWhileItStillHolds(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := homesController(t, 30*time.Minute)

	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	createdWorkspace(t, ctl, a, "again")
	passes(t, ctl, 1)

	sent := wire.count(nodeapi.CommandWorkspaceLaunch)
	if sent == 0 {
		t.Fatal("no start was sent")
	}

	homes.fail(errors.New("the file system is no longer proved"))
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != sent {
		t.Errorf("%d starts sent on a home whose file system is no longer proved", n-sent)
	}
}
