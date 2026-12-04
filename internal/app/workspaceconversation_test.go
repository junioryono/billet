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
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// The EFS file system the fake homes deliver, and the home a conversation kept there is.
const (
	fakeEFSRegion     = "us-west-2"
	fakeEFSFileSystem = "fs-0123456789abcdef0"
	fakeEFSHome       = config.HomesEFS + ":" + fakeEFSRegion + "/" + fakeEFSFileSystem
)

// renamedAccess is grantedAccess whose proof names the repository by an id a test sets: a
// repository renamed and its name given to another answers another id.
type renamedAccess struct {
	grantedAccess

	mu                       sync.Mutex
	repository, organisation int64
	// mints counts the repository tokens minted, by workspace id.
	mints map[string]int
	// refuse is GitHub refusing the owner a token.
	refuse bool
	// clock is the controller's, which a token minted here lasts an hour on.
	clock *tokenClock
}

func (r *renamedAccess) Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	r.mu.Lock()
	if r.mints == nil {
		r.mints = map[string]int{}
	}
	r.mints[ws.ID]++
	refuse, clock := r.refuse, r.clock
	r.mu.Unlock()

	if refuse {
		return github.RepositoryToken{}, github.ErrNoWriteAccess
	}

	if clock != nil {
		return github.NewRepositoryToken(grantedToken, clock.now().Add(time.Hour), ws.RepositoryID, ws.Repository), nil
	}

	return r.grantedAccess.Mint(ctx, ws)
}

// ProveOwner refuses as a mint does while refuse is set: a proof without a token is GitHub's
// same word (#1380).
func (r *renamedAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.refuse {
		return fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess)
	}

	return nil
}

func (r *renamedAccess) minted(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.mints[id]
}

func (r *renamedAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	proved := provedOctocat
	if r.repository != 0 {
		proved.Repository = r.repository
	}

	if r.organisation != 0 {
		proved.Organisation = r.organisation
	}

	return proved, nil
}

func (r *renamedAccess) set(repository, organisation int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.repository, r.organisation = repository, organisation
}

// conversationController is a controller whose node speaks this build's wire and attaches
// EFS homes, as a deployment that keeps conversations in its owners' homes does, its
// proofs answered by access.
func conversationController(t *testing.T, access *renamedAccess) (*workspacectl.Controller, *alloc.Allocator,
	*scriptedWire,
) {
	t.Helper()

	ctl, a, wire, _ := conversationControllerOf(t, access)

	return ctl, a, wire
}

// conversationControllerOf is conversationController and the configuration it reads,
// which a test may change between passes as an operator's restart would.
func conversationControllerOf(t *testing.T, access *renamedAccess) (*workspacectl.Controller, *alloc.Allocator,
	*scriptedWire, *config.WorkspacesConfig,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}

	access.mu.Lock()
	access.clock = clock
	access.mu.Unlock()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{Region: fakeEFSRegion,
			FileSystemID: fakeEFSFileSystem}}}

	ctl, a, wire, _, _ := controllerOnLedger(t, cfg, workspacectl.WithClock(clock.now),
		workspacectl.WithHomes(&fakeHomes{clock: clock}), workspacectl.WithWriteAccess(access))

	registerAt(t, a, wire, nodeapi.Version)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.Version}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	return ctl, a, wire, cfg
}

// registerAt registers the scripted node again in the ledger at version, which placement
// reads, and has the scripted wire answer under that registration.
func registerAt(t *testing.T, a *alloc.Allocator, wire *scriptedWire, version int) {
	t.Helper()

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: version, WireVersion: version, RunsWorkspaces: true, BuildsGoldens: true,
		GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode at %d: %v", version, err)
	}

	wire.mu.Lock()
	wire.epoch = epoch
	wire.mu.Unlock()
}

// lastStart is the workspace command of the newest start of kind the wire was asked.
func lastStart(t *testing.T, wire *scriptedWire, kind nodeapi.CommandKind) nodeapi.WorkspaceCommand {
	t.Helper()

	wire.mu.Lock()
	defer wire.mu.Unlock()

	for i := len(wire.asked) - 1; i >= 0; i-- {
		if wire.asked[i].Kind == kind && wire.asked[i].Workspace != nil {
			return *wire.asked[i].Workspace
		}
	}

	t.Fatalf("no %s was asked", kind)

	return nodeapi.WorkspaceCommand{}
}

// A RESUMED CONVERSATION IS ITS ASKER'S OWN, KEPT IN THEIR HOME, AND RESUMED ONLY IN ITS
// OWN REPOSITORY (#1037): a start that carried its owner's home records that its
// conversation is kept there; a resume looks the conversation up among the asker's own
// workspaces by GitHub's id for them, takes its repository and, unless the asker names
// one, its branch from the newest holder, and is refused for another repository by name
// or by GitHub's id, for an asker named by no id, for a conversation none of theirs
// recorded, while a workspace holds it, and with no branch either way; and the start
// carries the conversation, resumed, beside the workspace's name.
func TestAResumeIsTheAskersOwnConversationInItsOwnRepository(t *testing.T) {
	t.Parallel()

	access := &renamedAccess{}
	ctl, a, wire := conversationController(t, access)
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	golden := first.GoldenID

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != first.Conversation ||
		got.AgentResume || got.Name != "first" {
		t.Fatalf("the start carried conversation %q (resume %t) beside %q; want %q begun beside first",
			got.AgentConversation, got.AgentResume, got.Name, first.Conversation)
	}

	if row := workspaceRow(t, a, first.ID); row.ConversationHome != fakeEFSHome {
		t.Fatal("a start that carried its owner's home did not record its conversation kept there")
	}

	conversation := first.Conversation

	resume := func(name string, edit func(*workspacectl.CreateRequest)) (workspace.Workspace, error) {
		req := workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat", GoldenID: golden,
			OwnerID: provedOctocat.User, Resume: conversation}
		if edit != nil {
			edit(&req)
		}

		return ctl.Create(ctx, req)
	}

	// HELD WHILE ITS WORKSPACE RUNS, refused before GitHub is asked.
	if _, err := resume("early", func(r *workspacectl.CreateRequest) { r.Ref = "main" }); !errors.Is(err,
		alloc.ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a running workspace holds answered %v", err)
	}

	removeWorkspace(t, ctl, a, first.ID)

	// THE BRANCH ITS GUEST CLAIMED, as the discard's own read records it once the removal is.
	if err := a.SetCheckoutBranch(ctx, first.ID, "feature/resumed"); err != nil {
		t.Fatal(err)
	}

	// EACH REFUSED BY ITS OWN RULE, not by a later check that would refuse it anyway: the
	// golden's repository, the owner's proof, or a lookup that found nothing.
	for name, tc := range map[string]struct {
		edit func(*workspacectl.CreateRequest)
		says string
		is   error
	}{
		"another repository": {edit: func(r *workspacectl.CreateRequest) { r.Repository = "acme/other" },
			says: "resumes only in its own repository"},
		"nobody's by id": {edit: func(r *workspacectl.CreateRequest) { r.OwnerID = 0 },
			says: "names nobody by GitHub's id"},
		"another person's": {edit: func(r *workspacectl.CreateRequest) { r.OwnerID = provedOctocat.User + 1 },
			is: workspacectl.ErrConversationUnknown},
		"never recorded, named whole": {edit: func(r *workspacectl.CreateRequest) {
			r.Resume, r.Repository, r.Ref = "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10", "acme/web", "main"
		}, is: workspacectl.ErrConversationUnknown},
		"not a conversation": {edit: func(r *workspacectl.CreateRequest) { r.Resume = "0F8A3A3E-5C1D-4B7E-9A51-2E6B0C4D9F10" },
			says: "UUID in lower case"},
	} {
		_, err := resume("refused", tc.edit)

		switch {
		case !errors.Is(err, alloc.ErrWorkspaceRefused):
			t.Errorf("a resume of %s answered %v, want ErrWorkspaceRefused", name, err)
		case tc.says != "" && !strings.Contains(err.Error(), tc.says):
			t.Errorf("a resume of %s was refused %v, not by its own rule (%q)", name, err, tc.says)
		case tc.is != nil && !errors.Is(err, tc.is):
			t.Errorf("a resume of %s was refused %v, want %v", name, err, tc.is)
		}
	}

	// A REPOSITORY RENAMED AND ITS NAME GIVEN TO ANOTHER is not the conversation's.
	for name, ids := range map[string][2]int64{
		"its repository": {provedOctocat.Repository + 1, 0}, "its organisation": {0, provedOctocat.Organisation + 1},
	} {
		access.set(ids[0], ids[1])

		if _, err := resume("renamed", nil); err == nil || !strings.Contains(err.Error(), "by GitHub's ids") {
			t.Errorf("a resume whose GitHub proof names %s by another id answered %v", name, err)
		}
	}

	access.set(0, 0)

	if open, err := a.OpenWorkspaces(ctx); err != nil || len(open) != 0 {
		t.Fatalf("refused resumes recorded %d workspaces (%v)", len(open), err)
	}

	resumed, err := resume("resumed", nil)
	if err != nil {
		t.Fatalf("a resume naming neither repository nor ref: %v", err)
	}

	if resumed.Repository != "acme/web" || resumed.Ref != "feature/resumed" || resumed.Conversation != conversation ||
		!resumed.ConversationResumed {
		t.Fatalf("the resume recorded %s at %q on %q (resumed %t)", resumed.Repository, resumed.Ref,
			resumed.Conversation, resumed.ConversationResumed)
	}

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != conversation ||
		!got.AgentResume || got.Name != "resumed" {
		t.Fatalf("the resume's start carried %q (resume %t) beside %q; want %q resumed", got.AgentConversation,
			got.AgentResume, got.Name, conversation)
	}

	// CLONED, AT THE REF IT WAS CREATED ON, BESIDE ITS TOKEN: the conversation goes on in its
	// repository.
	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.Clone == nil || got.Clone.Ref != resumed.Ref ||
		resumed.Ref == "" {
		t.Fatalf("the resume's start carried clone %+v; want its ref %q cloned", got.Clone, resumed.Ref)
	}

	if tokens := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(tokens) == 0 ||
		tokens[len(tokens)-1] != grantedToken {
		t.Fatal("the resume's start carried no repository token beside its clone")
	}

	// HELD TO ResumeWire AT ITS DISPATCH, whatever its body says: a process that registered
	// older since the controller's read takes nothing.
	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceLaunch]
	wire.mu.Unlock()

	if floor != workspacectl.ResumeWire {
		t.Fatalf("the resume's start was dispatched at floor %d, want %d", floor, workspacectl.ResumeWire)
	}

	// NO BRANCH CLAIMED, AND NONE NAMED: refused, naming --ref's need; named, it goes ahead.
	removeWorkspace(t, ctl, a, resumed.ID)

	if _, err := resume("unbranched", nil); !errors.Is(err, workspacectl.ErrResumeNeedsRef) {
		t.Fatalf("a resume whose workspace claimed no branch, naming none, answered %v", err)
	}

	if _, err := resume("named", func(r *workspacectl.CreateRequest) { r.Ref = "main" }); err != nil {
		t.Fatalf("a resume naming its ref: %v", err)
	}
}

// A CONVERSATION KEPT ON ITS WORKSPACE'S OWN DISK ENDED WITH IT (#1037): a workspace whose
// start carried no home, as in a deployment keeping none, records none kept, and a
// resume of its conversation is refused saying so, whatever the asker names.
func TestAConversationNeverKeptInAHomeIsNotResumed(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := cloneController(t)
	golden := publishedGoldenFor(t, ctl, a)
	ctx := t.Context()

	first, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "homeless", By: "octocat", GoldenID: golden, OwnerID: provedOctocat.User})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if row := workspaceRow(t, a, first.ID); row.ConversationHome != "" {
		t.Fatal("a start that carried no home recorded its conversation kept in one")
	}

	removeWorkspace(t, ctl, a, first.ID)

	// ITS STOP OWED NO HOME AN ANSWER (#1316): none was kept.
	if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != "" {
		t.Fatalf("the stop of a workspace keeping no home recorded %q of one", got)
	}

	if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: golden, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"}); !errors.Is(err,
		workspacectl.ErrConversationNotKept) {
		t.Fatalf("a resume of a conversation never kept in a home answered %v", err)
	}
}

// ANOTHER BACKEND'S HOME IS ANOTHER HOME (#1037): a conversation kept in a CephFS home is
// refused a resume once the deployment's homes are EFS, saying where it was kept.
func TestAConversationKeptInAnotherBackendsHomeIsNotResumed(t *testing.T) {
	t.Parallel()

	ctl, a, _ := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "cephfs-kept")
	if err := a.SetConversationHome(ctx, first.ID, config.HomesCephFS); err != nil {
		t.Fatal(err)
	}

	removeWorkspace(t, ctl, a, first.ID)

	if got := workspaceRow(t, a, first.ID); got.ConversationHome != config.HomesCephFS {
		t.Fatalf("the workspace's conversation home moved to %q; a proof is never moved", got.ConversationHome)
	}

	_, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if !errors.Is(err, workspacectl.ErrConversationElsewhere) || !strings.Contains(err.Error(), "kept in a cephfs home") ||
		strings.Contains(err.Error(), fakeEFSFileSystem) {
		t.Fatalf("a resume of a conversation kept in another backend's home answered %v", err)
	}
}

// A RESUMED CONVERSATION IS NEVER SENT TO A PROCESS THAT CANNOT BE TOLD (#1037): placement
// takes it only to a node at ResumeWire, and any create only to one at the token's
// receiver's wire, above it (#1191); one whose process there is now older (a node rolled
// back after it registered) is ended before anything is fetched or minted for it, saying
// why, while it was handed to no host.
func TestAResumeIsNeverSentWhereItsAgentCannotBeTold(t *testing.T) {
	t.Parallel()

	ctl, a, wire, cfg := conversationControllerOf(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	resumeReq := func(name string) workspacectl.CreateRequest {
		return workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat", GoldenID: first.GoldenID,
			OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"}
	}

	// PLACED ONLY ON A NODE THAT CAN BE TOLD: the ledger's node below ResumeWire takes none,
	// nor, below the token's receiver's wire, which is above ResumeWire, an ordinary create
	// either (#1191).
	registerAt(t, a, wire, nodeapi.VersionWorkspaceClone-1)
	passes(t, ctl, 2)

	if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "plain", By: "octocat", GoldenID: first.GoldenID,
		OwnerID: provedOctocat.User}); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Fatalf("an ordinary create with only a node below the receiver's wire answered %v, want no capacity", err)
	}

	if _, err := ctl.Create(ctx, resumeReq("unplaced")); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Fatalf("a resume with only a node below ResumeWire answered %v, want no capacity", err)
	}

	// PLACED, THEN ITS PROCESS IS OLDER: ended, nothing sent or made.
	registerAt(t, a, wire, nodeapi.Version)
	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceClone - 1}
	wire.mu.Unlock()

	before := wire.count(nodeapi.CommandWorkspaceLaunch)

	resumed, err := ctl.Create(ctx, resumeReq("resumed"))
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before {
		t.Fatalf("a resume was sent to a process older than ResumeWire (%d launches, %d before)", got, before)
	}

	cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "could not be told to resume it") {
		t.Fatalf("the resume's compute is %s (%q), want refused for its host's wire", cmp.Phase, cmp.Detail)
	}

	for range 6 {
		if workspaceRow(t, a, resumed.ID).State.Terminal() {
			break
		}

		passes(t, ctl, 1)
	}

	// TAKEN BY A PROCESS THAT COULD BE TOLD, ITS ANSWER LOST, AND THAT PROCESS REPLACED BY AN
	// OLDER ONE: held, never stopped through a process that cannot let go of the home the
	// start was given.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.Version}
	wire.loseLaunch = true
	wire.mu.Unlock()

	taken, err := ctl.Create(ctx, resumeReq("taken"))
	if err != nil {
		t.Fatalf("Create resuming again: %v", err)
	}

	passes(t, ctl, 1)

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken start's compute is %s (%v), want launching", got.Phase, err)
	}

	// ITS HOST'S PROCESS OLDER, THEN NONE REGISTERED, while the deployment's network narrowed,
	// which would end any other start: the resume is judged first, and held.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceClone - 1}
	wire.mu.Unlock()

	cfg.Network.Egress = nil

	stops := wire.count(nodeapi.CommandWorkspaceDestroy)
	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.offline = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.offline = nil
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := wire.count(nodeapi.CommandWorkspaceDestroy); got != stops {
		t.Fatalf("a taken start was stopped through a process older than ResumeWire (%d destroys)", got-stops)
	}

	// NOR SENT AGAIN, whose answer the fake would lose too, leaving it launching.
	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
		t.Fatalf("a taken start was sent again to a process older than ResumeWire (%d launches)", got-launches)
	}

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken start's compute is %s (%v), want it held launching", got.Phase, err)
	}
}

// A RESUMED CREATE WHOSE OWNER GITHUB REFUSED A TOKEN IS NEVER STARTED (#1037): its
// checkout is cloned only beside a token, and a conversation continued beside nothing of
// its repository is not the one resumed, so its start is ended, saying why, with nothing
// sent; an ordinary create goes ahead without one, as before.
func TestAResumeWithoutATokenIsNeverStarted(t *testing.T) {
	t.Parallel()

	access := &renamedAccess{}
	ctl, a, wire := conversationController(t, access)
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	access.mu.Lock()
	access.refuse = true
	access.mu.Unlock()

	before := wire.count(nodeapi.CommandWorkspaceLaunch)

	resumed, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	passes(t, ctl, 2)

	if access.minted(resumed.ID) == 0 {
		t.Fatal("the resume's token was never asked for, so its refusal decided nothing")
	}

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before {
		t.Fatalf("a resume whose owner GitHub refused a token was sent (%d launches, %d before)", got, before)
	}

	cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "could not be cloned") {
		t.Fatalf("the resume's compute is %s (%q), want refused for want of a token", cmp.Phase, cmp.Detail)
	}

	// AN ORDINARY CREATE GOES AHEAD WITHOUT ONE.
	if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "plain", By: "octocat", GoldenID: first.GoldenID,
		OwnerID: provedOctocat.User}); err != nil {
		t.Fatalf("an ordinary create: %v", err)
	}

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before+1 {
		t.Fatalf("an ordinary create without a token was not sent (%d launches, %d before)", got, before)
	}
}

// A PLACED RESUME WHOSE HOST HAS NO PROCESS IS HELD, NOT ENDED (#1037): the deployment's
// network narrowed meanwhile, which would end it for good while it cannot be sent; once a
// process registers it is judged, and goes ahead when the network allows it again.
func TestAPlacedResumeWaitsForItsHostsProcess(t *testing.T) {
	t.Parallel()

	ctl, a, wire, cfg := conversationControllerOf(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	wire.mu.Lock()
	wire.offline = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	resumed, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	allow := cfg.Network.Egress
	cfg.Network.Egress = nil

	passes(t, ctl, 2)

	if got, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute); err != nil || got.Phase != workspace.PhasePlaced {
		t.Fatalf("the placed resume's compute is %s (%q, %v), want it held placed", got.Phase, got.Detail, err)
	}

	cfg.Network.Egress = allow

	wire.mu.Lock()
	wire.offline = nil
	wire.mu.Unlock()

	passes(t, ctl, 2)

	if row := workspaceRow(t, a, resumed.ID); row.State != workspace.StateRunning {
		t.Fatalf("the resume is %s once its host's process registered, want running", row.State)
	}
}

// A TAKEN RESUME GITHUB THEN REFUSES A TOKEN IS SETTLED BY ITS HOST, NEVER ENDED ON THE
// REFUSAL ALONE (#1037, #1380): its launch's answer lost, its token due again and refused, it
// is not sent again now; through a process at ResumeWire its host is asked what the start
// became, a VMM executing held launching (its guest may have cloned its checkout and started
// its agent, or be held short of its checkout, which a VMM executing does not tell apart) and
// one not there stopped; at a process older than that, the hold comes first and nothing is
// stopped.
func TestATakenResumeRefusedATokenIsSettledByItsHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		wire           int
		found, running bool
		stops          int
		want           workspace.Phase
	}{
		{"at the receiver's wire, its VMM running", nodeapi.Version, true, true, 0, workspace.PhaseLaunching},
		{"at the receiver's wire, its VMM not there", nodeapi.Version, false, false, 1, workspace.PhaseGone},
		// BELOW THE RECEIVER'S WIRE, AT ResumeWire AND ABOVE IT: never sent again, and never asked
		// what it became, since another machine under the node's name could answer it absent:
		// held, nothing stopped, until the node is upgraded or it is removed.
		{"at ResumeWire, its VMM not there", workspacectl.ResumeWire, false, false, 0, workspace.PhaseLaunching},
		{"below the receiver's wire, its VMM not there", nodeapi.VersionTokenReceiver - 1, false, false, 0,
			workspace.PhaseLaunching},
		{"below the receiver's wire, its VMM running", nodeapi.VersionTokenReceiver - 1, true, true, 0,
			workspace.PhaseLaunching},
		// AN ANSWER THAT SAYS A VMM NOT FOUND IS RUNNING SAYS NOTHING: held, nothing stopped.
		{"a contradictory answer", nodeapi.Version, false, true, 0, workspace.PhaseLaunching},
		{"older", nodeapi.VersionWorkspaceClone - 1, true, true, 0, workspace.PhaseLaunching},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			access := &renamedAccess{}
			ctl, a, wire := conversationController(t, access)
			ctx := t.Context()

			first := createdWorkspace(t, ctl, a, "first")
			passes(t, ctl, 2)
			removeWorkspace(t, ctl, a, first.ID)

			wire.mu.Lock()
			wire.loseLaunch = true
			wire.mu.Unlock()

			taken, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "taken", By: "octocat",
				GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
			if err != nil {
				t.Fatalf("Create resuming: %v", err)
			}

			passes(t, ctl, 1)

			if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil ||
				got.Phase != workspace.PhaseLaunching {
				t.Fatalf("the taken resume's compute is %s (%v), want launching", got.Phase, err)
			}

			access.mu.Lock()
			access.refuse = true
			access.mu.Unlock()

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.found, wire.running = tc.found, tc.running
			wire.mu.Unlock()

			access.clock.advance(2 * time.Hour)

			stops := wire.count(nodeapi.CommandWorkspaceDestroy)
			finds := wire.count(nodeapi.CommandWorkspaceFind)
			launches := wire.count(nodeapi.CommandWorkspaceLaunch)

			passes(t, ctl, 1)

			// SETTLED BY ITS HOST only at the receiver's wire, where its start would be sent: its
			// host was asked, so the refusal decided something; below it nothing is asked.
			want := tc.wire >= nodeapi.VersionTokenReceiver
			if asked := wire.count(nodeapi.CommandWorkspaceFind) > finds; asked != want {
				t.Fatalf("the taken resume's host was asked what it became: %t, want %t", asked, want)
			}

			// ASKED ONLY OF A PROCESS AT THE RECEIVER'S WIRE when it takes the question: one that
			// went older since the pass read it is never asked what a refused start became.
			if want {
				wire.mu.Lock()
				floor := wire.floors[nodeapi.CommandWorkspaceFind]
				wire.mu.Unlock()

				if floor != nodeapi.VersionTokenReceiver {
					t.Errorf("the question of what a refused start became was dispatched at floor %d, want %d", floor,
						nodeapi.VersionTokenReceiver)
				}
			}

			if got := wire.count(nodeapi.CommandWorkspaceDestroy) - stops; got != tc.stops {
				t.Fatalf("the taken resume was stopped %d times, want %d", got, tc.stops)
			}

			if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
				t.Fatalf("the taken resume was sent again (%d launches)", got-launches)
			}

			if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != tc.want {
				t.Fatalf("the taken resume's compute is %s (%v), want %s", got.Phase, err, tc.want)
			}

			// HELD, ITS HOST IS ASKED AT ITS PACE, never at every pass.
			if tc.want == workspace.PhaseLaunching && tc.wire >= nodeapi.VersionTokenReceiver {
				finds := wire.count(nodeapi.CommandWorkspaceFind)
				passes(t, ctl, 3)

				if got := wire.count(nodeapi.CommandWorkspaceFind) - finds; got != 0 {
					t.Errorf("a held start's host was asked %d more times within its pace", got)
				}
			}
		})
	}
}

// A RESUMED START OUTSTANDING UNDER A CONTROLLER WITH NO WORKSPACES CONFIGURATION (#1037):
// one no host took is ended, saying its home is not given, and one a host took is held,
// never stopped; the controller settles both and never fails for want of a home.
func TestAResumedStartUnderNoConfigurationIsSettled(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	unconfigured, err := workspacectl.New(a, wire, nil, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(grantedAccess{}))
	if err != nil {
		t.Fatalf("workspacectl.New with no configuration: %v", err)
	}

	resume := func(name string) workspace.Workspace {
		ws, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat",
			GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
		if err != nil {
			t.Fatalf("Create resuming: %v", err)
		}

		return ws
	}

	placed := resume("placed")

	// THE PLACED START'S PASS SAYS WHY IT ENDED IT; THE TAKEN ONE'S, BELOW, SAYS NOTHING, so a
	// pass that failed before it reached the start is never taken for a hold.
	for range 2 {
		if err := unconfigured.Pass(ctx); err != nil && !strings.Contains(err.Error(), "gives its workspaces none") {
			t.Fatalf("the unconfigured pass over a placed resume failed otherwise: %v", err)
		}
	}

	if cmp, err := a.WorkspaceCompute(ctx, placed.CurrentCompute); err != nil || cmp.Phase != workspace.PhaseRefused ||
		!strings.Contains(cmp.Detail, "gives its workspaces none") {
		t.Fatalf("the placed resume's compute is %s (%q, %v), want refused for its home", cmp.Phase, cmp.Detail, err)
	}

	for range 6 {
		if workspaceRow(t, a, placed.ID).State.Terminal() {
			break
		}

		passes(t, ctl, 1)
	}

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	taken := resume("taken")
	passes(t, ctl, 1)

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken resume's compute is %s (%v), want launching", got.Phase, err)
	}

	stops := wire.count(nodeapi.CommandWorkspaceDestroy)
	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	for range 2 {
		if err := unconfigured.Pass(ctx); err != nil {
			t.Fatalf("the unconfigured pass over a taken resume failed: %v", err)
		}
	}

	if got := wire.count(nodeapi.CommandWorkspaceDestroy) + wire.count(nodeapi.CommandWorkspaceLaunch); got !=
		stops+launches {
		t.Fatalf("a taken resume was stopped or sent again by a controller with no configuration")
	}

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken resume's compute is %s (%v), want it held launching", got.Phase, err)
	}
}

// A RESUMED CREATE STARTS ONLY IN THE HOME ITS CONVERSATION IS KEPT IN (#1037): its
// deployment's homes changed after the create (here, another EFS file system, as a
// controller restarted on another configuration), so its start is ended before anything
// is minted or sent, saying why and naming no host.
func TestAResumedCreateStartsOnlyInTheHomeItsConversationIsKeptIn(t *testing.T) {
	t.Parallel()

	ctl, a, wire, cfg := conversationControllerOf(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	resumed, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	if resumed.ResumeHome != fakeEFSHome {
		t.Fatalf("the resume needs the home %q, want %q", resumed.ResumeHome, fakeEFSHome)
	}

	cfg.Homes.EFS.FileSystemID = "fs-0fedcba9876543210"

	before := wire.count(nodeapi.CommandWorkspaceLaunch)

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before {
		t.Fatalf("a resume whose home the deployment no longer gives was sent (%d launches)", got-before)
	}

	cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "now gives its workspaces") ||
		strings.Contains(cmp.Detail, ctlNode) || strings.Contains(cmp.Detail, "fs-") {
		t.Fatalf("the resume's compute is %s (%q), want refused for its home, naming no host", cmp.Phase, cmp.Detail)
	}
}

// THE PROCESS READ WHERE THE START IS BUILT DECIDES IT (#1037): one that went older
// between the pass's first read and the one the start is built from holds the start, with
// nothing minted, made or sent, for the next pass to judge.
func TestAResumedStartHoldsForAProcessThatWentOlderInItsPass(t *testing.T) {
	t.Parallel()

	access := &renamedAccess{}
	ctl, a, wire := conversationController(t, access)
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	resumed, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	// EVERY READ OF ONE PASS BUT THE FIRST SAYS THE PROCESS IS OLDER.
	wire.mu.Lock()
	wire.wireReads = []int{nodeapi.Version, nodeapi.VersionWorkspaceClone - 1, nodeapi.VersionWorkspaceClone - 1,
		nodeapi.VersionWorkspaceClone - 1, nodeapi.VersionWorkspaceClone - 1}
	wire.mu.Unlock()

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
		t.Fatalf("a start whose process went older in its pass was sent (%d launches)", got-launches)
	}

	if cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute); err != nil || cmp.Phase != workspace.PhasePlaced {
		t.Fatalf("the start's compute is %s (%v), want it still placed, held", cmp.Phase, err)
	}

	if got := wire.homesSent(nodeapi.CommandWorkspaceLaunch); len(got) != 1 {
		t.Fatalf("homes were sent with %d launches, want only the first workspace's", len(got))
	}

	// NOTHING MINTED FOR IT: the hold comes before its token.
	if n := access.minted(resumed.ID); n != 0 {
		t.Fatalf("a start held for a process that went older in its pass minted %d tokens", n)
	}
}

// A SUSPENDED WORKSPACE'S RESUME RESTORES THE AGENT IT RAN, and is told no conversation
// (#1037): its guest starts no agent, and an id sent would claim a start that never was.
func TestASuspendedWorkspacesResumeCarriesNoConversation(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	ws := createdWorkspace(t, ctl, a, "suspended")
	passes(t, ctl, 2)

	sealable(t, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 3)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceResume); got.AgentConversation != "" || got.AgentResume ||
		got.Name != "suspended" {
		t.Fatalf("a suspended workspace's resume carried conversation %q (resume %t) beside %q; want none",
			got.AgentConversation, got.AgentResume, got.Name)
	}
}

// A START ASKED AGAIN PROVES NO HOME (#1037): its first send's answer was lost, and the
// VMM that send may have started read that send's metadata, which the second does not
// prove named the home; only a start no host was handed before records the proof.
func TestAStartAskedAgainProvesNoHome(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	ws := createdWorkspace(t, ctl, a, "retried")
	passes(t, ctl, 1)

	if cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute); err != nil ||
		cmp.Phase != workspace.PhaseLaunching {
		t.Fatalf("the lost start's compute is %s (%v), want launching", cmp.Phase, err)
	}

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.mu.Unlock()

	passes(t, ctl, 2)

	got := workspaceRow(t, a, ws.ID)
	if got.State != workspace.StateRunning || got.ConversationHome != "" {
		t.Fatalf("a start asked again is %s with its conversation home %q; want running, none proved", got.State,
			got.ConversationHome)
	}
}

// THE BRANCH A CONVERSATION WAS LAST ON IS ITS NEWEST HOLDER'S CLAIM (#1037), even where
// that holder's home proof was never recorded (its start asked again): it ran the agent on
// the conversation in the same repository and home, and the proof of the holder before it
// still says where the conversation is kept.
func TestAResumeTakesTheNewestHoldersBranch(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	if err := a.SetCheckoutBranch(ctx, first.ID, "feature/a"); err != nil {
		t.Fatal(err)
	}

	resume := func(name string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat",
			GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation})
		if err != nil {
			t.Fatalf("Create %s resuming: %v", name, err)
		}

		return ws
	}

	// ITS START'S FIRST ANSWER LOST, so its home is never proved.
	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	second := resume("second")
	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.mu.Unlock()

	passes(t, ctl, 2)

	if got := workspaceRow(t, a, second.ID); got.State != workspace.StateRunning || got.ConversationHome != "" {
		t.Fatalf("the second holder is %s with home %q; want running, none proved", got.State, got.ConversationHome)
	}

	removeWorkspace(t, ctl, a, second.ID)

	// A NEWER HOLDER THAT CLAIMED NO BRANCH is never covered by an older one's claim.
	if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "unbranched", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation}); !errors.Is(err,
		workspacectl.ErrResumeNeedsRef) || !strings.Contains(err.Error(), "second") {
		t.Fatalf("a resume after a holder that claimed no branch answered %v; want --ref asked for, naming it", err)
	}

	if err := a.SetCheckoutBranch(ctx, second.ID, "feature/b"); err != nil {
		t.Fatal(err)
	}

	if third := resume("third"); third.Ref != "feature/b" {
		t.Fatalf("a resume after a holder that claimed feature/b defaulted to %q", third.Ref)
	}
}

// removeWorkspace removes a workspace with discard and runs the controller until it is
// destroyed, its compute proved gone, as a person's removal is carried out.
func removeWorkspace(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, id string) {
	t.Helper()

	if err := a.RequestRemoval(t.Context(), id, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval %s: %v", id, err)
	}

	for range 6 {
		if workspaceRow(t, a, id).State == workspace.StateDestroyed {
			return
		}

		passes(t, ctl, 1)
	}

	t.Fatalf("workspace %s is %s after its removal, want destroyed", id, workspaceRow(t, a, id).State)
}

func workspaceRow(t *testing.T, a *alloc.Allocator, id string) workspace.Workspace {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("Workspace %s: %v", id, err)
	}

	return ws
}
