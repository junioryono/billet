package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// A person's own workspaces (ADR-017, #517): what `billet ws`, an MCP client and
// the app list, create, fork, suspend, resume and remove. One place decides who may
// do what (WorkspaceOps), and the HTTP routes here and the MCP tools both call it.
//
// A WORKSPACE IS ITS OWNER'S BY GITHUB'S ID FOR THEM, never by a login, which can be
// renamed and taken, and its owner may share it (#1322, workspaceshares.go): a person a
// share names sees it, and a collaborator attaches to it, only once GitHub says again
// that they may read (or write) its repository. Another person's workspace, an unknown
// one and one from before owners' ids were recorded answer exactly alike: there is
// none. What grants new access (a create, a fork, a resume, each of which mints a
// repository token into a guest) is proved again through the repository's workspaces
// App by the backend; what reads or stops one's own is ownership alone, so an owner
// who lost access, or a GitHub that does not answer, never keeps anybody from stopping
// their workspace.

// ErrNoWorkspace is a workspace the backend has no row for.
var ErrNoWorkspace = errors.New("api: no such workspace")

// WorkspaceOwner is the person a request acts for: their GitHub login and id.
type WorkspaceOwner struct {
	Login string
	ID    int64
}

// Workspaces is where the API acts on workspaces: the ledger and the workspace
// controller's requests, in a deployment. A method's error is ErrNoWorkspace, a
// *Refusal the backend worded, or anything else, which is could-not-tell.
type Workspaces interface {
	// OfOwner is one person's workspaces, newest first: the open ones, and the
	// ended ones when asked.
	OfOwner(ctx context.Context, ownerID int64, ended bool, limit int) ([]workspace.Workspace, error)
	// Get is one workspace, whoever's.
	Get(ctx context.Context, id string) (workspace.Workspace, error)
	// Create records a workspace of repository for owner, from golden or, empty,
	// the newest published golden of the repository, once the owner is proved able
	// to write to it, its checkout cloned at ref, empty for the default branch. With
	// resume, its agent resumes that conversation of the owner's (#1037), and an empty
	// repository or ref is the one the conversation's workspace held.
	Create(ctx context.Context, owner WorkspaceOwner, repository, name, golden, ref, resume string,
		acceptUnsettled bool) (
		workspace.Workspace, error)
	// Fork records a fork of the source for its owner, once proved.
	Fork(ctx context.Context, owner WorkspaceOwner, sourceID, name, branch string) (workspace.Workspace, error)
	// Resume records a resume, once the owner is proved.
	Resume(ctx context.Context, id, by string) error
	// Request records a suspend.
	Request(ctx context.Context, id string, req workspace.Request, by string) error
	// Remove records a removal, guarded when its owner asked it without discard: one
	// carried out only once its guest, every write to its checkout held, reports the
	// checkout saved (#1039).
	Remove(ctx context.Context, id, by string, guarded bool) error
	// Checkout is what a workspace's checkout holds that a removal would lose, as
	// its guest reports it; an error is could-not-tell, a *CheckoutUnread one that
	// says why.
	Checkout(ctx context.Context, ws workspace.Workspace) (Checkout, error)
	// SetCheckoutBranch records the branch its guest said the checkout is on, empty for
	// none claimed (#1037).
	SetCheckoutBranch(ctx context.Context, id, branch string) error

	// Shares is who workspace id is shared with (#1322).
	Shares(ctx context.Context, id string) ([]workspace.Share, error)
	// SharedWith is the workspaces a share names person in, by GitHub's id for them,
	// newest first: the open ones, and the ended ones when asked.
	SharedWith(ctx context.Context, person int64, ended bool, limit int) ([]workspace.Workspace, error)
	// ResolveGrantee names login by GitHub's id, through the workspaces App serving ws's
	// repository: ErrNotProved for a login GitHub knows nobody by, anything else
	// could-not-tell.
	ResolveGrantee(ctx context.Context, ws workspace.Workspace, login string) (int64, error)
	// ProveGrantee proves person, by GitHub's id, able to read ws's repository, or to
	// write it when write: ErrNotProved is GitHub's refusal, ErrTooManyProofs a question
	// past ask's payer's budget, anything else could-not-tell. Unless ask is fresh, a proof
	// GitHub gave recently may answer.
	ProveGrantee(ctx context.Context, ws workspace.Workspace, person int64, write bool, ask Ask) error
	// Share records a share its owner asked, its grantee already proved, and answers it.
	Share(ctx context.Context, call ShareCall) (workspace.Share, error)
	// Unshare revokes the share of ws naming the person by login or GitHub id, or the
	// writers share for GranteeWriters, recording owner as who did; ErrNoShare for none.
	Unshare(ctx context.Context, id string, owner WorkspaceOwner, kind workspace.GranteeKind, login string,
		githubID int64) (workspace.Share, error)
}

// ErrNoShare is a share the backend has no row for.
var ErrNoShare = errors.New("api: the workspace is not shared with that grantee")

// Checkout is the work a workspace's checkout holds that is nowhere else: changes
// not committed and commits not on the remote, as the guest reports them, and how
// many more of each than it named.
type Checkout struct {
	Uncommitted     []string
	UncommittedMore int
	Unpushed        []string
	UnpushedMore    int
	// Branch is the branch the guest says the checkout is on, empty for none: its claim,
	// which the reader held to the ref grammar (#1037).
	Branch string
}

// branchReadBound bounds the read of a discarded workspace's branch, which decides
// nothing about the removal and is never waited on past it (#1037).
const branchReadBound = 2 * time.Second

// CheckoutUnread is a checkout whose contents could not be read, and why, in billet's
// words: never the guest's.
type CheckoutUnread struct {
	Why string
}

func (e *CheckoutUnread) Error() string { return "the checkout could not be read: " + e.Why }

// maxNamed bounds how much of a guest's report one refusal names.
const maxNamed = 10

// Refusal is an answer that is not the success asked for: its status, its code
// and billet's words, which never quote GitHub or the request beyond what it named,
// and quote a guest only labelled as its claim, bounded and quoted.
type Refusal struct {
	Status        int
	Code, Message string
}

func (r *Refusal) Error() string { return r.Message }

// The codes the workspace routes answer with; a GitHub link the edge refuses as
// held elsewhere answers CodeConflict too.
const (
	CodeConflict   = apiwire.CodeConflict
	CodeNotOffered = apiwire.CodeNotOffered
)

// workspacesListed bounds a list of one person's workspaces.
const workspacesListed = 500

// The workspace routes' bodies are apiwire's, a leaf billet's command line reads
// too without linking the server.
type (
	WorkspaceResponse      = apiwire.WorkspaceResponse
	WorkspaceList          = apiwire.WorkspaceList
	CreateWorkspaceRequest = apiwire.CreateWorkspaceRequest
	ForkWorkspaceRequest   = apiwire.ForkWorkspaceRequest
	ShareRequest           = apiwire.ShareRequest
	ShareResponse          = apiwire.ShareResponse
	WorkspaceShare         = apiwire.WorkspaceShare
)

// WorkspaceOps decides who may act on which workspace, and acts through the
// backend. The HTTP routes and the MCP tools both call it, so there is one place
// that decides.
type WorkspaceOps struct {
	ws Workspaces
}

// NewWorkspaceOps is the operations over ws; nil ws is a control plane whose edge
// serves no workspaces, and every operation answers not_offered.
func NewWorkspaceOps(ws Workspaces) *WorkspaceOps { return &WorkspaceOps{ws: ws} }

var (
	refuseNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge offers no workspaces"}
	refuseNotRunning = &Refusal{http.StatusConflict, CodeConflict, "the workspace is not running"}
	refuseNotGitHub  = &Refusal{http.StatusForbidden, CodeForbidden,
		"a workspace belongs to a GitHub user; sign in with GitHub"}
	refuseNoScope = &Refusal{http.StatusForbidden, CodeForbidden,
		"this token was not approved for workspaces"}
	refuseNoWorkspace = &Refusal{http.StatusNotFound, CodeNotFound, "no such workspace"}
	refuseUnreadable  = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the workspace could not be read just now; try again"}
	refuseGrantEnded = &Refusal{http.StatusUnauthorized, CodeUnauthenticated,
		"this request's sign-in ended while it was answered; sign in again"}
)

// owner is the person a grant acts for, or why it may not act on workspaces at all.
func (o *WorkspaceOps) owner(g *webauth.Grant) (WorkspaceOwner, *Refusal) {
	if o == nil || o.ws == nil {
		return WorkspaceOwner{}, refuseNotOffered
	}

	if g.IsApplication() {
		return WorkspaceOwner{}, refuseApplicationOnPerson
	}

	if !g.Permits(webauth.ScopeWorkspaces) {
		return WorkspaceOwner{}, refuseNoScope
	}

	id, ok := g.Principal.GitHubID()
	login, named := g.Principal.GitHubLogin()
	if !ok || !named {
		return WorkspaceOwner{}, refuseNotGitHub
	}

	return WorkspaceOwner{Login: login, ID: id}, nil
}

// asRefusal is a backend's error as an answer: its own words when it worded one,
// not_found for none, and could-not-tell for anything else.
func asRefusal(err error) *Refusal {
	if r, ok := errors.AsType[*Refusal](err); ok {
		return r
	}

	if errors.Is(err, ErrNoWorkspace) {
		return refuseNoWorkspace
	}

	if errors.Is(err, ErrNoShare) {
		return &Refusal{http.StatusNotFound, CodeNotFound, "the workspace is not shared with them"}
	}

	return &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the workspace could not be read or recorded just now; try again"}
}

// own is a workspace the grant's person owns. Another's, an unknown one and one
// whose owner was never recorded by id all answer as none, and a read that failed
// as could-not-tell, which says nothing of whose it is.
func (o *WorkspaceOps) own(ctx context.Context, owner WorkspaceOwner, id string) (workspace.Workspace, *Refusal) {
	if workspace.CheckID(id) != nil {
		return workspace.Workspace{}, refuseNoWorkspace
	}

	ws, err := o.ws.Get(ctx, id)
	switch {
	case errors.Is(err, ErrNoWorkspace):
		return workspace.Workspace{}, refuseNoWorkspace
	case err != nil:
		return workspace.Workspace{}, refuseUnreadable
	case ws.OwnerID <= 0 || ws.OwnerID != owner.ID:
		return workspace.Workspace{}, refuseNoWorkspace
	}

	return ws, nil
}

// List is the grant's person's workspaces.
func (o *WorkspaceOps) List(ctx context.Context, g *webauth.Grant, ended bool) (WorkspaceList, *Refusal) {
	owner, refused := o.owner(g)
	if refused != nil {
		return WorkspaceList{}, refused
	}

	list, err := o.ws.OfOwner(ctx, owner.ID, ended, workspacesListed)
	if err != nil {
		return WorkspaceList{}, refuseUnreadable
	}

	out := WorkspaceList{Workspaces: make([]WorkspaceResponse, 0, len(list))}
	for i := range list {
		// THE ROW'S OWN ID DECIDES, whatever the backend was asked: a list is only
		// ever the person's own.
		if list[i].OwnerID == owner.ID {
			out.Workspaces = append(out.Workspaces, workspaceResponse(&list[i]))
		}
	}

	return out, nil
}

// Get is one of the grant's person's workspaces.
func (o *WorkspaceOps) Get(ctx context.Context, g *webauth.Grant, id string) (WorkspaceResponse, *Refusal) {
	resp, refused := o.get(ctx, g, id)

	// A REQUEST THAT ENDED WHILE IT WAS READ IS ANSWERED NOTHING OF THE WORKSPACE, whatever
	// the reads found or refused: its grant may have ended (a revocation, a proxy's token
	// expiring), and the answer was read for it before. THE GRANT ITSELF IS ASKED, since its
	// end reaches a request bound to it only on a goroutine of its own, AND BOTH DEADLINES
	// AGAINST THE CLOCK, since a deadline passes before the timer that says so has run.
	if settled := settle(ctx, g, refused, time.Now()); settled != nil {
		return WorkspaceResponse{}, settled
	}

	return resp, nil
}

// settle is what a read for g in ctx answers at now, given what its reads refused: a grant
// that ended first, as unauthenticated; then a refusal the reads already knew, which a
// request's own end does not make could-not-tell; then a request that ended, unreadable.
func settle(ctx context.Context, g *webauth.Grant, refused *Refusal, now time.Time) *Refusal {
	if !g.HoldsAt(now) {
		return refuseGrantEnded
	}

	if refused != nil {
		return refused
	}

	return afterRead(ctx, g, now)
}

// get is Get's reads, before the session is asked whether its answer may be said.
func (o *WorkspaceOps) get(ctx context.Context, g *webauth.Grant, id string) (WorkspaceResponse, *Refusal) {
	a, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	var shares []workspace.Share

	if a.Owner() {
		var err error
		if shares, err = o.ws.Shares(ctx, a.Workspace.ID); err != nil {
			return WorkspaceResponse{}, refuseUnreadable
		}
	}

	resp := o.response(&a, shares)
	agent := o.agentOf(ctx, a.Workspace)

	// A SHARE REVOKED, OR GRANTED AGAIN, OR GITHUB'S NEWER NO, WHILE ITS GUEST WAS ASKED
	// answers nothing either: the grant that let this person see it, and GitHub's word on
	// it, are read again, a yes still kept costing nothing, and the answer is the workspace
	// and role as that last read found them.
	var again *Refusal

	if !a.Owner() {
		// THE SAME QUESTION the person was first let in on: a writer's, for the writers share.
		var last Access
		if last, again = o.proved(ctx, a, a.ProvedWriter, proveCached, workspace.ActionView); again == nil {
			resp = o.response(&last, nil)

			// AN AGENT READ OF ANOTHER COMPUTE, or of a workspace that stopped meanwhile, is
			// not this answer's.
			if last.Workspace.State != workspace.StateRunning ||
				last.Workspace.CurrentCompute != a.Workspace.CurrentCompute {
				agent = nil
			}
		}
	}

	resp.Agent = agent

	if again != nil {
		return WorkspaceResponse{}, again
	}

	return resp, nil
}

// afterRead is why a show read for g in ctx may not be answered at now, or nil. THE GRANT IS
// ASKED ONCE, AND FIRST: one that ended is refused as unauthenticated, never asked to try
// again, since a retry would only be refused then; a request that ended is unreadable.
func afterRead(ctx context.Context, g *webauth.Grant, now time.Time) *Refusal {
	if !g.HoldsAt(now) {
		return refuseGrantEnded
	}

	if d, ok := ctx.Deadline(); (ok && !now.Before(d)) || ctx.Err() != nil {
		return refuseUnreadable
	}

	return nil
}

// stillAuthorised says a request and its grant both still hold at now: neither ended, and
// neither's deadline passed by the clock.
func stillAuthorised(ctx context.Context, g *webauth.Grant, now time.Time) bool {
	return afterRead(ctx, g, now) == nil
}

// AgentState is what a workspace's coding agent is doing, as its guest reports it (#1324).
type AgentState = apiwire.AgentState

// AgentStateReader is a backend that reads what a running workspace's coding agent is
// doing, as its guest reports it (#1324): bounded, and never an error, so a guest that is
// slow or absent is an unknown read and never keeps the workspace from being shown. A
// backend without it shows every agent's state unknown.
type AgentStateReader interface {
	AgentState(ctx context.Context, ws workspace.Workspace) AgentState
}

// agentOf is ws's agent's state for its show: none for a workspace that does not run, and
// the backend's read, labelled the guest's, for one that does.
func (o *WorkspaceOps) agentOf(ctx context.Context, ws workspace.Workspace) *AgentState {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return nil
	}

	reader, ok := o.ws.(AgentStateReader)
	if !ok {
		return &AgentState{Read: apiwire.AgentUnknown, Why: apiwire.AgentWhyNotOffered,
			ReportedBy: apiwire.AgentReportedByGuest}
	}

	state := reader.AgentState(ctx, ws)
	state.ReportedBy = apiwire.AgentReportedByGuest

	return &state
}

// Attachable is a workspace that runs now which the grant's person may attach a
// terminal to (#511, ADR-040): their own, whose write access the caller proves again, or
// one shared with them as a collaborator, GitHub asked again now whether they may write
// its repository (#1322), the question counted against their budget. The same decision
// every workspace route makes, and the one attach asks.
func (o *WorkspaceOps) Attachable(ctx context.Context, g *webauth.Grant, id string) (Access, *Refusal) {
	return o.attachable(ctx, g, id, proveFresh)
}

// AttachableAgain is Attachable asked of a terminal already open, at its recheck: its
// question is counted against nobody's budget, which the edge's places and its recheck
// interval bound, so a budget spent by others never ends a terminal.
func (o *WorkspaceOps) AttachableAgain(ctx context.Context, g *webauth.Grant, id string) (Access, *Refusal) {
	return o.attachable(ctx, g, id, proveFreshBounded)
}

func (o *WorkspaceOps) attachable(ctx context.Context, g *webauth.Grant, id string, fresh asking,
) (Access, *Refusal) {
	a, refused := o.access(ctx, g, id, workspace.ActionAttach, fresh)
	if refused != nil {
		return Access{}, refused
	}

	if ws := a.Workspace; ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return Access{}, refuseNotRunning
	}

	return a, nil
}

// Create records a workspace for the grant's person.
func (o *WorkspaceOps) Create(ctx context.Context, g *webauth.Grant, req CreateWorkspaceRequest,
) (WorkspaceResponse, *Refusal) {
	owner, refused := o.owner(g)
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	if req.Golden != "" && workspace.CheckID(req.Golden) != nil {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"golden is a golden's id, 32 lowercase hexadecimal digits"}
	}
	if err := workspace.CheckName(req.Name); err != nil {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"name is a lowercase DNS label of 1 to 63 letters, digits and inner hyphens"}
	}
	resume := ""
	if req.Resume != nil {
		resume = *req.Resume
	}
	if req.Resume != nil && workspace.CheckConversation(resume) != nil {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"resume is a conversation's id, a UUID in lower case"}
	}
	// A RESUMED CONVERSATION MAY NAME NO REPOSITORY: its own workspace's is the one.
	if owner, name, ok := strings.Cut(req.Repository, "/"); (resume == "" || req.Repository != "") &&
		(!ok || owner == "" || name == "" || strings.Contains(name, "/") || len(req.Repository) > 140) {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"repository is owner/name"}
	}
	if guestclone.CheckRef(req.Ref) != nil {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"ref is a branch, a tag or a whole commit, as git names one, of at most 255 printable characters"}
	}

	ws, err := o.ws.Create(ctx, owner, req.Repository, req.Name, req.Golden, req.Ref, resume, req.AcceptUnsettled)
	if err != nil {
		return WorkspaceResponse{}, asRefusal(err)
	}

	return workspaceResponse(&ws), nil
}

// Fork records a fork of one of the grant's person's workspaces.
func (o *WorkspaceOps) Fork(ctx context.Context, g *webauth.Grant, id string, req ForkWorkspaceRequest,
) (WorkspaceResponse, *Refusal) {
	_, owner, refused := o.owned(ctx, g, id, "fork it")
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	if err := workspace.CheckName(req.Name); err != nil {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"name is a lowercase DNS label of 1 to 63 letters, digits and inner hyphens"}
	}
	if len(req.Branch) > 200 {
		return WorkspaceResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest, "branch is too long"}
	}

	ws, err := o.ws.Fork(ctx, owner, id, req.Name, req.Branch)
	if err != nil {
		return WorkspaceResponse{}, asRefusal(err)
	}

	return workspaceResponse(&ws), nil
}

// Suspend records a suspend of one of the grant's person's workspaces.
func (o *WorkspaceOps) Suspend(ctx context.Context, g *webauth.Grant, id string) (WorkspaceResponse, *Refusal) {
	return o.request(ctx, g, id, workspace.RequestSuspend)
}

// Resume records a resume of one of the grant's person's workspaces.
func (o *WorkspaceOps) Resume(ctx context.Context, g *webauth.Grant, id string) (WorkspaceResponse, *Refusal) {
	return o.request(ctx, g, id, workspace.RequestResume)
}

// Remove records a destroy of one of the person's workspaces. Unless discard, it is
// refused while the checkout holds work that is nowhere else, or while what it
// holds cannot be read: a removed workspace's disks are gone (the owner's decision
// of 2026-12-01 on #517), and suspend keeps everything.
//
// A CLEAN ANSWER IS BOUND TO THE DESTROY IT ALLOWS (#1039, the review of #517 in
// #1062): a removal without discard is recorded guarded, and carried out only once
// the guest, every write to its checkout held, reports it saved again, so a write
// between this read and the destroy refuses the removal rather than being lost.
func (o *WorkspaceOps) Remove(ctx context.Context, g *webauth.Grant, id string, discard bool,
) (WorkspaceResponse, *Refusal) {
	ws, owner, refused := o.owned(ctx, g, id, "remove it")
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	// ALREADY ASKED FOR, OR UNDER WAY: the removal stands as it was accepted, and
	// asking again neither reads the checkout nor records anything; but discard over
	// a guarded removal not yet under way lifts its guard.
	underWay := ws.State == workspace.StateDestroying
	lifts := discard && ws.GuardedRemoval() && !underWay

	if !ws.State.Terminal() && (ws.Request == workspace.RequestDestroy || underWay) && !lifts {
		return workspaceResponse(&ws), nil
	}

	var read *Checkout

	if !discard {
		c, refused := o.unsaved(ctx, &ws)
		if refused != nil {
			return WorkspaceResponse{}, refused
		}

		read = c
	}

	if err := o.ws.Remove(ctx, id, owner.Login, !discard); err != nil {
		return WorkspaceResponse{}, asRefusal(err)
	}

	// THE BRANCH ITS READ CLAIMED IS RECORDED ONLY ONCE THE REMOVAL IS (#1037), so the
	// record never costs the removal its deadline.
	if read != nil {
		o.recordBranch(ctx, ws.ID, read.Branch)
	}

	// A DISCARD'S BRANCH IS ASKED ONLY ONCE THE REMOVAL IS RECORDED, so nothing it waits
	// on can cost the removal its deadline.
	if discard {
		o.claimBranch(ctx, &ws)
	}

	ws, refused = o.own(ctx, owner, id)
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	return workspaceResponse(&ws), nil
}

// unsaved refuses the removal of a workspace whose checkout holds work that is
// nowhere else, naming it as the guest reports it, or whose checkout cannot be
// read; it answers the checkout it read, nil when there was none to read.
func (o *WorkspaceOps) unsaved(ctx context.Context, ws *workspace.Workspace) (*Checkout, *Refusal) {
	// GONE: nothing is left to lose.
	if ws.State == workspace.StateDestroyed || ws.State == workspace.StateFailed {
		return nil, nil
	}

	c, err := o.ws.Checkout(ctx, *ws)
	if err != nil {
		why := ""
		if u, ok := errors.AsType[*CheckoutUnread](err); ok && u.Why != "" {
			why = " (" + u.Why + ")"
		}

		return nil, &Refusal{Status: http.StatusServiceUnavailable, Code: CodeUnavailable, Message: "whether workspace " +
			ws.ID + "'s checkout holds work that is nowhere else could not be read" + why + ", so it was not " +
			"removed: remove it with discard to lose whatever it holds, or suspend it to keep everything"}
	}
	if len(c.Uncommitted)+c.UncommittedMore == 0 && len(c.Unpushed)+c.UnpushedMore == 0 {
		return &c, nil
	}

	// A REFUSED REMOVAL RECORDS WHAT BRANCH ITS GUEST CLAIMS TOO, for a create that resumes
	// its conversation (#1037).
	o.recordBranch(ctx, ws.ID, c.Branch)

	words := "workspace " + ws.ID + "'s checkout holds work that is nowhere else, so it was not removed. As " +
		"its guest reports it:"
	if len(c.Uncommitted)+c.UncommittedMore > 0 {
		words += " changes not committed: " + named(c.Uncommitted, c.UncommittedMore) + "."
	}
	if len(c.Unpushed)+c.UnpushedMore > 0 {
		words += " commits not on the remote: " + named(c.Unpushed, c.UnpushedMore) + "."
	}

	return nil, &Refusal{Status: http.StatusConflict, Code: CodeConflict, Message: words + " Push or commit it, " +
		"remove the workspace with discard to lose it, or suspend it to keep everything"}
}

// claimBranch records the branch a workspace's guest says its checkout is on, as its
// removal with discard is recorded (#1037): asked once, bounded, only of a running
// workspace, and never a reason to refuse or hold the removal. Anything but an answer is
// recorded as no branch claimed, but for a discard lifting a guarded removal, whose own
// read of the checkout, moments before, recorded what the guest said then.
func (o *WorkspaceOps) claimBranch(ctx context.Context, ws *workspace.Workspace) {
	var c Checkout

	err := errCheckoutNotRunning

	if ws.State == workspace.StateRunning {
		readCtx, cancel := context.WithTimeout(ctx, branchReadBound)
		c, err = o.ws.Checkout(readCtx, *ws)

		cancel()
	}

	if err != nil {
		if ws.GuardedRemoval() {
			return
		}

		c.Branch = ""
	}

	o.recordBranch(ctx, ws.ID, c.Branch)
}

// recordBranch records the branch a workspace's guest claimed, under a bound of its own, so
// a read that spent the whole of its bound still records what it found (#1037).
func (o *WorkspaceOps) recordBranch(ctx context.Context, id, branch string) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), branchReadBound)
	defer cancel()

	//nolint:errcheck // the branch is an observation for a later create, and a record that fails decides nothing about a removal.
	o.ws.SetCheckoutBranch(recordCtx, id, branch)
}

// errCheckoutNotRunning is a discard's branch read of a workspace that is not running:
// its guest cannot be asked, so no branch is claimed.
var errCheckoutNotRunning = errors.New("the workspace is not running")

// named is some of a guest's names, each quoted and bounded, and how many more: those
// past what is shown here, and the more the guest counted and did not name.
func named(names []string, more int) string {
	shown := make([]string, 0, min(len(names), maxNamed))
	for _, n := range names[:min(len(names), maxNamed)] {
		if len(n) > 200 {
			n = n[:200]
		}
		shown = append(shown, strconv.Quote(n))
	}

	words := strings.Join(shown, ", ")
	if more += len(names) - len(shown); more > 0 {
		if words == "" {
			return fmt.Sprintf("%d, not named", more)
		}

		words += fmt.Sprintf(" and %d more", more)
	}

	return words
}

// request records one explicit request for a workspace the person owns, and
// answers the workspace as it then stands.
func (o *WorkspaceOps) request(ctx context.Context, g *webauth.Grant, id string, req workspace.Request,
) (WorkspaceResponse, *Refusal) {
	_, owner, refused := o.owned(ctx, g, id, string(req)+" it")
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	var err error
	if req == workspace.RequestResume {
		err = o.ws.Resume(ctx, id, owner.Login)
	} else {
		err = o.ws.Request(ctx, id, req, owner.Login)
	}
	if err != nil {
		return WorkspaceResponse{}, asRefusal(err)
	}

	ws, refused := o.own(ctx, owner, id)
	if refused != nil {
		return WorkspaceResponse{}, refused
	}

	return workspaceResponse(&ws), nil
}

// workspaceResponse is ws as its owner is shown it, but for its shares.
func workspaceResponse(ws *workspace.Workspace) WorkspaceResponse {
	return WorkspaceResponse{Role: workspace.BasisOwner, ID: ws.ID, Name: ws.Name, Repository: ws.Repository, Organisation: ws.Organisation,
		Owner: ws.Owner, Golden: ws.GoldenID, State: ws.ShownState(), Storage: ws.DestroyProof.Describe(),
		Request:     string(ws.Request),
		RequestedBy: ws.RequestedBy, RequestedAt: stamp(ws.RequestedAt), Branch: ws.Branch,
		ForkedFrom: ws.ForkedFrom, Recovery: ws.Recovery, IdleWarnedAt: stamp(ws.IdleWarnedAt),
		TokenRefusal: ws.TokenRefusal.Describe(), SecretsRefusal: ws.SecretsRefusal.Describe(ws.GoldenID),
		HomePersistRefusal: ws.HomePersistRefusal.Describe(ws.GoldenID),
		RemovalRefusal:     ws.RemovalRefusal.Describe(), RemovalGuarded: ws.GuardedRemoval(),
		Ref: ws.Ref, Clone: string(ws.Clone),
		CloneRefusal: ws.CloneRefusal.Describe(ws.Repository, ws.Ref, ws.GoldenID),
		Conversation: ws.Conversation, ConversationResumed: ws.ConversationResumed,
		ConversationInHome: ws.ConversationHome != "", CheckoutBranch: ws.CheckoutBranch,
		HomeUnsettled: workspace.DescribeHomeUnsettled(ws.HomeUnsettled),
		CreatedAt:     stamp(ws.CreatedAt), UpdatedAt: stamp(ws.UpdatedAt), DestroyedAt: stamp(ws.DestroyedAt)}
}

// stamp is a ledger time as RFC 3339 in UTC, or as the ledger wrote it when it does
// not parse, or empty.
func stamp(s string) string {
	if s == "" {
		return ""
	}

	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}

	return t.UTC().Format(time.RFC3339)
}

// The workspace routes' handlers.

func (a *API) writeRefusal(w http.ResponseWriter, r *Refusal) {
	WriteError(w, r.Status, r.Code, r.Message)
}

func (a *API) listWorkspaces(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	all := r.URL.Query().Get("all")
	if all != "" && all != "true" && all != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "all is true or false")

		return
	}

	shared := r.URL.Query().Get("shared")
	if shared != "" && shared != "true" && shared != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "shared is true or false")

		return
	}

	var (
		list    WorkspaceList
		refused *Refusal
	)

	if shared == "true" {
		list, refused = a.workspaces.ListShared(r.Context(), g, all == "true")
	} else {
		list, refused = a.workspaces.List(r.Context(), g, all == "true")
	}

	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, list)
}

func (a *API) getWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	ws, refused := a.workspaces.Get(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, ws)
}

// readBody reads a request's one JSON object, refusing a member it does not name,
// one named in another case (encoding/json matches names without regard to case)
// and one named twice (it keeps the last).
func readBody(r *http.Request, into any) *Refusal {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, "the body could not be read whole"}
	}

	if !exactMembers(body, into) {
		return &Refusal{http.StatusBadRequest, CodeBadRequest,
			"the body names a member this route does not read, or names one twice"}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(into); err != nil {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, "the body is not the JSON object this route reads"}
	}
	// THE BODY ENDS WITH THE OBJECT: More answers false for a stray closing bracket and
	// for a read that failed, so nothing but the end of the body is the end.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, "the body holds more than one JSON value"}
	}

	return nil
}

func (a *API) createWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req CreateWorkspaceRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	ws, refused := a.workspaces.Create(r.Context(), g, req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, ws)
}

func (a *API) forkWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req ForkWorkspaceRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	ws, refused := a.workspaces.Fork(r.Context(), g, r.PathValue("id"), req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, ws)
}

// removeWorkspace records a destroy, discarding the checkout's unsaved work only
// when ?discard=true says to.
func (a *API) removeWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// DISCARD IS ONE UNAMBIGUOUS TRUE, OR NOTHING: a query that does not parse, or
	// names discard twice, is refused before anything is recorded.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["discard"]) > 1 {
		a.writeRefusal(w, &Refusal{Status: http.StatusBadRequest, Code: CodeBadRequest,
			Message: "discard is given once, as true, or not at all"})

		return
	}

	ws, refused := a.workspaces.Remove(r.Context(), g, r.PathValue("id"), q.Get("discard") == "true")
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, ws)
}

func (a *API) requestWorkspace(
	act func(context.Context, *webauth.Grant, string) (WorkspaceResponse, *Refusal),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		ws, refused := act(r.Context(), g, r.PathValue("id"))
		if refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		WriteJSON(w, http.StatusAccepted, ws)
	}
}

// exactMembers reports whether body is a JSON object, or null, whose members each
// name one of into's members exactly, as its json tags spell them, once, and none
// null but a pointer's: encoding/json would read a null string as an empty one.
func exactMembers(body []byte, into any) bool {
	// names maps each member to whether it may be null: only a pointer's, which is
	// how a route tells a member given as nothing from one not given.
	names := map[string]bool{}

	t := reflect.TypeOf(into)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")

		if f.IsExported() && name != "" && name != "-" {
			names[name] = f.Type.Kind() == reflect.Pointer
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))

	tok, err := dec.Token()
	if err != nil {
		return false
	}

	if tok == nil {
		return true
	}

	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return false
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] {
			return false
		}

		nullable, named := names[key]
		if !named {
			return false
		}

		seen[key] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || (string(value) == "null" && !nullable) {
			return false
		}
	}

	return true
}
