package app

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// cloneOf is what the ledger says became of ws's clone.
func cloneOf(t *testing.T, a *alloc.Allocator, id string) (workspace.CloneState, workspace.CloneRefusal) {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("read workspace %s: %v", id, err)
	}

	return ws.Clone, ws.CloneRefusal
}

// cloneController is tokenController whose host speaks the clone's wire.
func cloneController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *tokenClock) {
	t.Helper()

	ctl, a, wire, _, clock := cloneControllerWithAccess(t)

	return ctl, a, wire, clock
}

// cloneControllerWithAccess is cloneController with the access its tokens are minted by.
func cloneControllerWithAccess(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire,
	*tokenAccess, *tokenClock,
) {
	t.Helper()

	ctl, a, wire, access, clock := tokenController(t)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	wire.mu.Unlock()

	return ctl, a, wire, access, clock
}

// publishedGoldenFor builds and publishes acme/web's golden through the controller, as
// runningWorkspace does before its create, and answers its id.
func publishedGoldenFor(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator) string {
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

	return g.ID
}

// clonesSent is every clone a launch carried, in order.
func (w *scriptedWire) clonesSent() []*nodeapi.WorkspaceClone {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []*nodeapi.WorkspaceClone

	for idx := range w.asked {
		if c := &w.asked[idx]; c.Kind == nodeapi.CommandWorkspaceLaunch {
			out = append(out, c.Workspace.Clone)
		}
	}

	return out
}

// A CREATE'S LAUNCH ASKS ITS GUEST TO CLONE, AND EACH PASS ASKS WHAT BECAME OF IT UNTIL THE
// GUEST SAYS (#1150): an answer with no outcome leaves it pending, a host is asked at most
// once each find interval, and the outcome the guest gives is recorded and asked no more.
func TestACreatesCloneIsAskedAndWhatBecameOfItRecordedOnce(t *testing.T) {
	t.Parallel()

	ctl, a, wire, clock := cloneController(t)
	ws := runningWorkspace(t, ctl, a)

	if sent := wire.clonesSent(); len(sent) == 0 || sent[0] == nil || sent[0].Ref != "" {
		t.Fatalf("the create's launch carried %v, want a clone of the default branch", sent)
	}

	if state, _ := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Fatalf("the clone is %q with no answer yet, want pending", state)
	}

	asked := wire.count(nodeapi.CommandWorkspaceClone)
	if asked == 0 {
		t.Fatal("the running workspace's host was never asked what became of its clone")
	}

	passes(t, ctl, 3)

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != asked {
		t.Errorf("the host was asked %d more times within one find interval", got-asked)
	}

	wire.mu.Lock()
	wire.clone = &nodeapi.CloneOutcome{State: "refused", Reason: "ref_not_found"}
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 1)

	if state, why := cloneOf(t, a, ws.ID); state != workspace.CloneRefused || why != workspace.CloneRefNotFound {
		t.Fatalf("the clone is %q/%q after the guest refused it, want refused/ref_not_found", state, why)
	}

	settled := wire.count(nodeapi.CommandWorkspaceClone)

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != settled {
		t.Errorf("a settled clone was asked about %d more times", got-settled)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("a refused clone left the workspace %s (%v), want it running", got.State, err)
	}
}

// AN ANSWER NO GUEST OF THIS BILLET'S GIVES IS COULD-NOT-TELL, and the clone stays
// pending; a golden older than the clone is said so, naming nothing the guest wrote.
func TestAClonesAnswerIsRecordedOnlyWhole(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer    nodeapi.CloneOutcome
		wantState workspace.CloneState
		wantWhy   workspace.CloneRefusal
	}{
		"a reason the guest has not": {nodeapi.CloneOutcome{State: "refused", Reason: "fatal: auth"}, workspace.ClonePending, ""},
		"cloned at no commit":        {nodeapi.CloneOutcome{State: "cloned"}, workspace.CloneCloned, ""},
		"cloned at no git commit":    {nodeapi.CloneOutcome{State: "cloned", Commit: "HEAD"}, workspace.ClonePending, ""},
		"the host's word and the guest's": {nodeapi.CloneOutcome{GoldenPredates: true, State: "cloned",
			Commit: strings.Repeat("ab", 20)}, workspace.ClonePending, ""},
		"both of the host's words": {nodeapi.CloneOutcome{GoldenPredates: true, NotAsked: true},
			workspace.ClonePending, ""},
		"still pending":               {nodeapi.CloneOutcome{State: "pending"}, workspace.ClonePending, ""},
		"cloned":                      {nodeapi.CloneOutcome{State: "cloned", Commit: strings.Repeat("ab", 20)}, workspace.CloneCloned, ""},
		"a golden older than a clone": {nodeapi.CloneOutcome{GoldenPredates: true}, workspace.CloneRefused, workspace.CloneGoldenPredates},
		"a VMM never asked":           {nodeapi.CloneOutcome{NotAsked: true}, workspace.CloneRefused, workspace.CloneNotAsked},
	} {
		ctl, a, wire, clock := cloneController(t)

		wire.mu.Lock()
		wire.clone = &c.answer
		wire.mu.Unlock()

		ws := runningWorkspace(t, ctl, a)

		clock.advance(time.Minute)
		passes(t, ctl, 1)

		if state, why := cloneOf(t, a, ws.ID); state != c.wantState || why != c.wantWhy {
			t.Errorf("%s: the clone is %q/%q, want %q/%q", name, state, why, c.wantState, c.wantWhy)
		}
	}
}

// A HOST BELOW THE TOKEN'S RECEIVER'S WIRE IS STARTED NOTHING (#1191): a create's clone
// rides its repository token, which such a host would merge into its guest's metadata, so
// the start waits, its clone pending, and nothing is minted or asked of the host. The
// clone's own wire (VersionWorkspaceClone) is below the receiver's, so no host that takes a
// token predates the clone.
func TestACreateOnAHostBelowTheReceiversWireWaitsItsClonePending(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := cloneControllerWithAccess(t)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "waiting", By: "test",
		GoldenID: publishedGoldenFor(t, ctl, a), Ref: "main",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	minted := func() int {
		access.mu.Lock()
		defer access.mu.Unlock()

		return access.minted
	}

	before := minted()

	clock.advance(time.Minute)
	passes(t, ctl, 3)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != 0 {
		t.Errorf("a host below the receiver's wire was sent %d starts", got)
	}

	if got := minted(); got != before {
		t.Errorf("%d tokens minted for a start a host below the receiver's wire cannot take", got-before)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Errorf("the workspace is %s (%v), want it still creating", got.State, err)
	}

	if state, why := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Errorf("the clone is %q/%q, want it pending", state, why)
	}
}

// A START WITHOUT A REPOSITORY TOKEN ASKS NO CLONE, AND SAYS WHY (#1150): nothing then
// proves the repository cloned is the one the workspace was created for, by GitHub's id.
func TestACreateStartedWithoutATokenClonesNothingAndSaysWhy(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := cloneControllerWithAccess(t)
	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	ws := runningWorkspace(t, ctl, a)

	for _, sent := range wire.clonesSent() {
		if sent != nil {
			t.Fatalf("a start with no token carried a clone %+v", sent)
		}
	}

	clock.advance(time.Minute)
	passes(t, ctl, 1)

	if state, why := cloneOf(t, a, ws.ID); state != workspace.CloneRefused || why != workspace.CloneNoToken {
		t.Errorf("the clone is %q/%q, want refused/no_token", state, why)
	}
}

// A START ASKED AGAIN OF AN OLDER HOST NEVER SETTLES A CLONE AN EARLIER ATTEMPT MAY HAVE
// ASKED FOR: one below the token's receiver's wire is asked nothing until it is upgraded
// (#1191), the clone left pending, and asked again once it is.
func TestAStartAskedAgainOfAnOlderHostLeavesItsClonePending(t *testing.T) {
	t.Parallel()

	ctl, a, wire, clock := cloneController(t)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "relaunched", By: "test",
		GoldenID: publishedGoldenFor(t, ctl, a), Ref: "main",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if sent := wire.clonesSent(); len(sent) == 0 || sent[0] == nil {
		t.Fatalf("the first start carried no clone: %v", sent)
	}

	// THE HOST'S PROCESS IS NOW OLDER, and the start whose answer was lost waits for it.
	wire.mu.Lock()
	wire.loseLaunch = false
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	launched, asked := len(wire.clonesSent()), wire.count(nodeapi.CommandWorkspaceClone)

	clock.advance(time.Minute)
	passes(t, ctl, 3)

	if sent := wire.clonesSent(); len(sent) != launched {
		t.Fatalf("the start was asked again of a host below the receiver's wire: %v", sent[launched:])
	}

	if state, why := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Errorf("a clone an earlier attempt asked for was recorded %q/%q, want it left pending", state, why)
	}

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != asked {
		t.Errorf("the older host was asked %d times what became of a clone", got-asked)
	}

	// UPGRADED, THE START IS ASKED AGAIN, ITS CLONE WITH IT, and the workspace runs.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 3)

	if sent := wire.clonesSent(); len(sent) <= launched || sent[len(sent)-1] == nil {
		t.Fatalf("the start was not asked again of the upgraded host with its clone: %v", sent[launched:])
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s (%v) after its start was asked again, want running", got.State, err)
	}
}

// A GUEST THAT NEVER ANSWERS IS ASKED LESS OFTEN EACH TIME (#1150), so it costs its node's
// command loop less and less, and once it answers it is asked at the find interval again.
func TestAGuestThatNeverAnswersIsAskedLessOften(t *testing.T) {
	t.Parallel()

	ctl, a, wire, clock := cloneController(t)
	ws := runningWorkspace(t, ctl, a)

	asks := func(advance time.Duration) int {
		t.Helper()

		before := wire.count(nodeapi.CommandWorkspaceClone)

		clock.advance(advance)
		passes(t, ctl, 1)

		return wire.count(nodeapi.CommandWorkspaceClone) - before
	}

	// ONE UNANSWERED ASK SO FAR: the next is a find interval and more away, then twice it.
	if got := asks(31 * time.Second); got != 0 {
		t.Fatalf("a guest that left one ask unanswered was asked again %d times within twice the interval", got)
	}

	if got := asks(31 * time.Second); got != 1 {
		t.Fatalf("a guest left unanswered past twice the interval was asked %d times, want once", got)
	}

	if got := asks(61 * time.Second); got != 0 {
		t.Fatalf("a guest that left two asks unanswered was asked again %d times within four times the interval", got)
	}

	if got := asks(61 * time.Second); got != 1 {
		t.Fatalf("a guest left unanswered past four times the interval was asked %d times, want once", got)
	}

	// AN ANSWER, EVEN ONE STILL PENDING, puts the asks back at the find interval.
	wire.mu.Lock()
	wire.clone = &nodeapi.CloneOutcome{State: string(guestclone.Pending)}
	wire.mu.Unlock()

	// THREE UNANSWERED: eight times the interval.
	if got := asks(239 * time.Second); got != 0 {
		t.Fatalf("a guest that left three asks unanswered was asked again %d times within eight times the interval", got)
	}

	if got := asks(2 * time.Second); got != 1 {
		t.Fatalf("a guest left unanswered past eight times the interval was asked %d times, want once", got)
	}

	if got := asks(31 * time.Second); got != 1 {
		t.Fatalf("a guest that answered was asked %d times a find interval later, want once", got)
	}

	// AND THE SPACING STOPS GROWING at ten minutes, however long the guest is silent.
	wire.mu.Lock()
	wire.clone = nil
	wire.mu.Unlock()

	for i := range 8 {
		if got := asks(601 * time.Second); got != 1 {
			t.Fatalf("ask %d of a silent guest: asked %d times in ten minutes, want once", i, got)
		}
	}

	if state, _ := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Errorf("an unanswered clone is %q, want pending", state)
	}
}

// WHY A START ASKED NO CLONE IS RECORDED ONLY ONCE THE START IS PROVED (#1150): a start no
// node process took may be taken next by one that carries the clone, so it settles nothing.
func TestAStartNothingTookSettlesNoClone(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := cloneControllerWithAccess(t)
	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "untaken", By: "test",
		GoldenID: publishedGoldenFor(t, ctl, a),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got == 0 {
		t.Fatal("no start was sent")
	}

	if state, why := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Fatalf("a start nothing took settled the clone %q/%q, want it pending", state, why)
	}

	// THE NEXT START IS TAKEN, still without a token, and says why.
	wire.mu.Lock()
	wire.unattempted = false
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if state, why := cloneOf(t, a, ws.ID); state != workspace.CloneRefused || why != workspace.CloneNoToken {
		t.Errorf("the clone after a start taken without a token is %q/%q, want refused/no_token", state, why)
	}
}

// A REF THE GUEST'S GRAMMAR REFUSES IS REFUSED AT THE CREATE, before anything is recorded.
func TestACreateNamingARefGitRefusesIsRefused(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := cloneController(t)

	// A GOLDEN IS PUBLISHED, so the same create at a ref git takes is recorded, and only the
	// ref refuses the first.
	golden := publishedGoldenFor(t, ctl, a)

	request := func(name, ref string) workspacectl.CreateRequest {
		return workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name,
			By: "test", GoldenID: golden, Ref: ref}
	}

	if _, err := ctl.Create(t.Context(), request("flagged", "--upload-pack=touch")); !errors.Is(err,
		alloc.ErrWorkspaceRefused) {
		t.Fatalf("a create naming a ref git reads as a flag = %v, want ErrWorkspaceRefused", err)
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded %d workspaces (%v)", len(open), err)
	}

	if _, err := ctl.Create(t.Context(), request("taken", "main")); err != nil {
		t.Fatalf("the same create at a ref git takes = %v", err)
	}
}

// AN ANSWER IN NO FORM A HOST GIVES IS SILENCE (#1150): it settles nothing and spaces the
// asks out as an unanswered one does, never putting them back at the find interval.
func TestAMalformedAnswerIsAskedLessOftenLikeSilence(t *testing.T) {
	t.Parallel()

	ctl, a, wire, clock := cloneController(t)

	wire.mu.Lock()
	wire.clone = &nodeapi.CloneOutcome{State: "cloning"}
	wire.mu.Unlock()

	ws := runningWorkspace(t, ctl, a)

	asks := func(advance time.Duration) int {
		t.Helper()

		before := wire.count(nodeapi.CommandWorkspaceClone)

		clock.advance(advance)
		passes(t, ctl, 1)

		return wire.count(nodeapi.CommandWorkspaceClone) - before
	}

	if got := asks(31 * time.Second); got != 0 {
		t.Fatalf("a guest whose answer was malformed was asked again %d times within twice the interval", got)
	}

	if got := asks(31 * time.Second); got != 1 {
		t.Fatalf("a guest whose answer was malformed was asked %d times past twice the interval, want once", got)
	}

	if state, _ := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Errorf("a clone answered malformed is %q, want pending", state)
	}
}
