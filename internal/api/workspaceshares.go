package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// A WORKSPACE SHARED WITH TEAMMATES (#1322). Its owner lets a person, by GitHub's id, or
// everyone GitHub says may write its repository, reach it as a viewer (the workspace and
// its previews) or a collaborator (a terminal too). A share grants nothing on its own:
// the grantee is proved again through the repository's workspaces App whenever they use
// it, able to read the repository for a named viewer's sight, and able to write it for
// a terminal or for anything the writers share gives. GitHub's refusal is a workspace
// that does not exist, and GitHub not answering is could-not-tell.
//
// What the owner alone may do stays theirs: suspend, resume, fork, remove and share. A
// person the workspace is shared with who asks for one of those, or for a terminal a
// viewer is not given, is told so once their sight of it is proved; anyone else is
// answered as about a workspace that does not exist.

// Access is how a grant's person reaches one workspace: as its owner, or by a share at
// Basis (viewer or collaborator). Via is the share that gave it, the one naming them or
// the writers', and Version when that share was granted; ProvedWriter says GitHub was
// asked, and said, that they may write its repository.
type Access struct {
	Workspace    workspace.Workspace
	Person       int64
	Basis        string
	Via          workspace.GranteeKind
	Version      string
	ProvedWriter bool
}

// Owner says the access is the workspace's owner's.
func (a Access) Owner() bool { return a.Basis == workspace.BasisOwner }

// Holds says the shares s still give the access's person what it needs to do act, without
// asking GitHub again: the owner always; a person by the very grant that gave it, at a role
// that still permits act. A share revoked and granted again between two looks is not the
// grant that gave it.
func (a Access) Holds(shares []workspace.Share, act workspace.Action) bool {
	if a.Owner() {
		return true
	}

	return workspace.SharedWith(shares, a.Person).Still(a.Via, a.Version, act)
}

// asking is how access asks GitHub about a grantee.
type asking int

const (
	// proveCached may take GitHub's yes from the last few minutes, the person paying for
	// any question asked: a read and a preview.
	proveCached asking = iota
	// proveFresh asks GitHub now, the person paying: a terminal's open, as often as it is
	// asked for.
	proveFresh
	// proveFreshBounded asks GitHub now, counted against nobody's budget: an open
	// terminal's recheck, which the edge's places and its recheck interval bound.
	proveFreshBounded
)

// Ask is how a grantee's proof may be answered, and who pays for asking GitHub. Fresh
// asks GitHub whatever it said lately. Payer is the GitHub id whose hourly budget the
// question is counted against, the person who asked for it; zero counts it against
// nobody's, for a question something else bounds: a terminal's open and recheck, which
// the edge's places for terminals bound.
type Ask struct {
	Fresh bool
	Payer int64
}

// askFor is how a question asked as how is asked of the backend.
func askFor(person int64, how asking) Ask {
	switch how {
	case proveFresh:
		return Ask{Fresh: true, Payer: person}
	case proveFreshBounded:
		return Ask{Fresh: true}
	}

	return Ask{Payer: person}
}

// ErrTooManyProofs is a proof the backend did not ask GitHub for: the person, or every
// person together, asked as many this hour as the installation can spare.
var ErrTooManyProofs = errors.New("api: too many questions of GitHub this hour")

// refuseUnasked and refuseGrantGone answer exactly as refuseNoWorkspace does, as a
// workspace that does not exist, and say apart why to the code that reads them: a
// question past its person's budget, which says nothing of what GitHub would answer, and
// a grant revoked or replaced while GitHub was asked.
var (
	refuseUnasked   = &Refusal{http.StatusNotFound, CodeNotFound, "no such workspace"}
	refuseGrantGone = &Refusal{http.StatusNotFound, CodeNotFound, "no such workspace"}
)

// Unasked says r is a grantee's question that was not asked of GitHub for its budget:
// could-not-tell to a binding already standing, though a person is answered as about a
// workspace that does not exist.
func Unasked(r *Refusal) bool { return r == refuseUnasked }

var (
	refuseTooManyProofs = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many questions of GitHub this hour about whom workspaces are shared with, yours or everyone's; " +
			"try again later in the hour"}
	refuseGranteeUnproved = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"GitHub could not be asked whether this workspace's repository is yours to see; try again"}
	refuseGranteeLostWrite = &Refusal{http.StatusForbidden, CodeForbidden,
		"GitHub no longer says you may write to this workspace's repository, so it gives you no terminal"}
)

// refuseNotTheirs is a person a workspace is shared with asking for what their basis
// does not give them.
func refuseNotTheirs(basis, what string) *Refusal {
	return &Refusal{http.StatusForbidden, CodeForbidden, "this workspace is shared with you as a " + basis +
		"; only its owner may " + what}
}

// access is how g's person reaches workspace id to do act, or why they may not: the
// owner by GitHub's id; a person a share names, proved able to read its repository (to
// write it for a terminal); anyone the writers share reaches, proved able to write it.
// Another's workspace, one shared with them that GitHub does not say they may see, and
// an unknown one answer alike, as one that does not exist; a read or a proof that could
// not be made is could-not-tell. fresh asks GitHub rather than take a recent proof.
func (o *WorkspaceOps) access(ctx context.Context, g *webauth.Grant, id string, act workspace.Action, fresh asking,
) (Access, *Refusal) {
	person, refused := o.owner(g)
	if refused != nil {
		return Access{}, refused
	}

	if workspace.CheckID(id) != nil {
		return Access{}, refuseNoWorkspace
	}

	ws, err := o.ws.Get(ctx, id)

	switch {
	case errors.Is(err, ErrNoWorkspace):
		return Access{}, refuseNoWorkspace
	case err != nil:
		return Access{}, refuseUnreadable
	case ws.OwnerID > 0 && ws.OwnerID == person.ID:
		return Access{Workspace: ws, Person: person.ID, Basis: workspace.BasisOwner}, nil
	case ws.OwnerID <= 0:
		// A WORKSPACE FROM BEFORE ITS OWNER'S ID WAS RECORDED is the operator's alone.
		return Access{}, refuseNoWorkspace
	}

	shares, err := o.ws.Shares(ctx, ws.ID)
	if err != nil {
		return Access{}, refuseUnreadable
	}

	s := workspace.SharedWith(shares, person.ID)
	named := Access{Workspace: ws, Person: person.ID, Basis: string(s.Named), Via: workspace.GranteePerson,
		Version: s.NamedAt}
	writers := Access{Workspace: ws, Person: person.ID, Basis: string(s.Writers), Via: workspace.GranteeWriters,
		Version: s.WritersAt, ProvedWriter: true}

	switch {
	case s.Named == "" && s.Writers == "":
		return Access{}, refuseNoWorkspace
	case s.Named.Permits(act) && act == workspace.ActionView:
		// A NAMED PERSON SEES IT while GitHub says they may read its repository.
		return o.proved(ctx, named, false, fresh, act)
	case s.Named.Permits(act) || s.Writers.Permits(act):
		// A TERMINAL, AND ANYTHING THE WRITERS SHARE GIVES, is a writer's.
		// A NAMED SHARE IS PREFERRED, being the owner's word about this one person: a
		// revoked writers share then leaves alone what it also gave.
		via := named
		if !s.Named.Permits(act) {
			via = writers
		}

		via.ProvedWriter = true

		a, refused := o.proved(ctx, via, true, fresh, act)
		if refused != refuseNoWorkspace || act == workspace.ActionView || s.Named == "" {
			return a, refused
		}

		// A NAMED PERSON GITHUB NO LONGER LETS WRITE is told so only while GitHub says
		// they may still read: one who reads nothing either learns nothing of it.
		if _, refused := o.proved(ctx, named, false, fresh, workspace.ActionView); refused != nil {
			return Access{}, refused
		}

		if s.Named.Permits(act) {
			return Access{}, refuseGranteeLostWrite
		}

		return Access{}, refuseNotTheirs(string(s.Named), "attach a terminal")
	}

	// SHARED WITH THEM, BUT NOT FOR THIS: said only once their sight of it is proved.
	sight, refused := o.access(ctx, g, id, workspace.ActionView, fresh)
	if refused != nil {
		return Access{}, refused
	}

	return Access{}, refuseNotTheirs(sight.Basis, "attach a terminal")
}

// proved is a once GitHub says its person may read its workspace's repository, or write
// it when write, and the grant that gave it still stands, read again after GitHub answered,
// so a share revoked while GitHub was asked gives nothing. A question past its person's
// budget answers as a workspace that does not exist: a person who is not its owner may not
// learn from the budget which workspaces are shared.
func (o *WorkspaceOps) proved(ctx context.Context, a Access, write bool, fresh asking, act workspace.Action,
) (Access, *Refusal) {
	a, refused := o.provedOr429(ctx, a, write, fresh, act)
	if refused == refuseTooManyProofs {
		return Access{}, refuseUnasked
	}

	return a, refused
}

// provedOr429 is proved, a question past its budget answered as such: for the person's
// own list, which names no workspace they could not otherwise learn of.
func (o *WorkspaceOps) provedOr429(ctx context.Context, a Access, write bool, fresh asking, act workspace.Action,
) (Access, *Refusal) {
	err := o.ws.ProveGrantee(ctx, a.Workspace, a.Person, write, askFor(a.Person, fresh))

	switch {
	case errors.Is(err, ErrNotProved):
		return Access{}, refuseNoWorkspace
	case errors.Is(err, ErrTooManyProofs):
		return Access{}, refuseTooManyProofs
	case err != nil:
		return Access{}, refuseGranteeUnproved
	}

	// READ AGAIN AFTER GITHUB ANSWERED, the workspace with its shares: the grant must
	// still stand, the repository be the one proved, and what is answered (its compute,
	// its role) is this read's.
	ws, err := o.ws.Get(ctx, a.Workspace.ID)

	switch {
	case errors.Is(err, ErrNoWorkspace):
		return Access{}, refuseGrantGone
	case err != nil:
		return Access{}, refuseUnreadable
	case ws.RepositoryID != a.Workspace.RepositoryID || ws.OrganisationID != a.Workspace.OrganisationID ||
		!strings.EqualFold(ws.Repository, a.Workspace.Repository) || ws.OwnerID != a.Workspace.OwnerID:
		return Access{}, refuseGrantGone
	}

	shares, err := o.ws.Shares(ctx, ws.ID)
	if err != nil {
		return Access{}, refuseUnreadable
	}

	now := workspace.SharedWith(shares, a.Person)
	if !now.Still(a.Via, a.Version, act) {
		return Access{}, refuseGrantGone
	}

	a.Workspace = ws
	if a.Via == workspace.GranteeWriters {
		a.Basis = string(now.Writers)
	} else {
		a.Basis = string(now.Named)
	}

	return a, nil
}

// AccessOn is how g's person reaches workspace id to do act on the very grant via names,
// version its id, proved again through GitHub: a binding that grant opened authorised
// again, which another grant standing beside it does not answer for (#1322). Their own
// workspace is theirs on no grant.
func (o *WorkspaceOps) AccessOn(ctx context.Context, g *webauth.Grant, id string, act workspace.Action,
	via workspace.GranteeKind, version string,
) (Access, *Refusal) {
	person, refused := o.owner(g)
	if refused != nil {
		return Access{}, refused
	}

	if workspace.CheckID(id) != nil {
		return Access{}, refuseNoWorkspace
	}

	ws, err := o.ws.Get(ctx, id)

	switch {
	case errors.Is(err, ErrNoWorkspace):
		return Access{}, refuseNoWorkspace
	case err != nil:
		return Access{}, refuseUnreadable
	case ws.OwnerID > 0 && ws.OwnerID == person.ID:
		return Access{Workspace: ws, Person: person.ID, Basis: workspace.BasisOwner}, nil
	case ws.OwnerID <= 0:
		return Access{}, refuseNoWorkspace
	}

	shares, err := o.ws.Shares(ctx, ws.ID)
	if err != nil {
		return Access{}, refuseUnreadable
	}

	if !workspace.SharedWith(shares, person.ID).Still(via, version, act) {
		return Access{}, refuseGrantGone
	}

	// THE WRITERS SHARE IS A WRITER'S, and so is a terminal.
	write := via == workspace.GranteeWriters || act == workspace.ActionAttach

	return o.proved(ctx, Access{Workspace: ws, Person: person.ID, Via: via, Version: version, ProvedWriter: write},
		write, proveCached, act)
}

// owned is workspace id when g's person owns it; a person it is shared with is told only
// its owner may do what, once their sight of it is proved, and anyone else is answered
// as about a workspace that does not exist.
func (o *WorkspaceOps) owned(ctx context.Context, g *webauth.Grant, id, what string,
) (workspace.Workspace, WorkspaceOwner, *Refusal) {
	owner, refused := o.owner(g)
	if refused != nil {
		return workspace.Workspace{}, WorkspaceOwner{}, refused
	}

	a, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)

	switch {
	case refused != nil:
		return workspace.Workspace{}, WorkspaceOwner{}, refused
	case !a.Owner():
		return workspace.Workspace{}, WorkspaceOwner{}, refuseNotTheirs(a.Basis, what)
	}

	return a.Workspace, owner, nil
}

// Access is how g's person reaches workspace id to do act, proved again through GitHub
// for a person it is shared with: what a preview is authorised by (#1322).
func (o *WorkspaceOps) Access(ctx context.Context, g *webauth.Grant, id string, act workspace.Action,
) (Access, *Refusal) {
	return o.access(ctx, g, id, act, proveCached)
}

// ListShared is the workspaces shared with the grant's person by a share naming them,
// each shown only once GitHub says they may still read its repository: one GitHub
// refuses is left out, and one GitHub could not be asked about is could-not-tell. The
// writers share names nobody, and lists nothing.
func (o *WorkspaceOps) ListShared(ctx context.Context, g *webauth.Grant, ended bool) (WorkspaceList, *Refusal) {
	list, refused := o.listShared(ctx, g, ended)

	// A REQUEST WHOSE SESSION ENDED WHILE IT WAS LISTED is answered nothing of it, as a show is.
	if settled := settle(ctx, g, refused, time.Now()); settled != nil {
		return WorkspaceList{}, settled
	}

	return list, nil
}

// ProofKeeper is a backend that says, asking GitHub nothing, whether GitHub's yes to person
// seeing ws (writing it, with write) is still kept and stands: what a shared list holds its
// rows to once every row was proved, so a refusal another request heard meanwhile answers it.
type ProofKeeper interface {
	ProofKept(ws workspace.Workspace, person int64, write bool) bool
}

// listShared is ListShared's reads, before the session is asked whether its answer may be
// said.
func (o *WorkspaceOps) listShared(ctx context.Context, g *webauth.Grant, ended bool) (WorkspaceList, *Refusal) {
	person, refused := o.owner(g)
	if refused != nil {
		return WorkspaceList{}, refused
	}

	list, err := o.ws.SharedWith(ctx, person.ID, ended, workspacesListed)
	if err != nil {
		return WorkspaceList{}, refuseUnreadable
	}

	out := WorkspaceList{Workspaces: make([]WorkspaceResponse, 0, len(list))}

	// ONE QUESTION A REPOSITORY: rows of one repository share GitHub's answer within this
	// list, so a list of many asks no more than it has repositories.
	type repository struct {
		id, organisation int64
		name             string
	}

	refusedIn := map[repository]bool{}
	listed := make([]repository, 0, len(list))
	proved := make([]Access, 0, len(list))

	for i := range list {
		ws := &list[i]

		// THE ROW'S OWN SHARES DECIDE, whatever the backend was asked.
		shares, err := o.ws.Shares(ctx, ws.ID)
		if err != nil {
			return WorkspaceList{}, refuseUnreadable
		}

		shared := workspace.SharedWith(shares, person.ID)
		if shared.Named == "" || ws.OwnerID == person.ID {
			continue
		}

		repo := repository{id: ws.RepositoryID, organisation: ws.OrganisationID, name: strings.ToLower(ws.Repository)}
		if refusedIn[repo] {
			continue
		}

		a, refused := o.provedOr429(ctx, Access{Workspace: *ws, Person: person.ID, Basis: string(shared.Named),
			Via: workspace.GranteePerson, Version: shared.NamedAt}, false, proveCached, workspace.ActionView)

		switch {
		case refused == refuseNoWorkspace:
			// GITHUB'S NO for this repository answers its other rows.
			refusedIn[repo] = true

			continue
		case refused == refuseGrantGone:
			continue
		case refused != nil:
			return WorkspaceList{}, refused
		case !ended && a.Workspace.State.Terminal():
			// ENDED WHILE GITHUB WAS ASKED: not in a list of open ones.
			continue
		}

		listed = append(listed, repo)
		proved = append(proved, a)
	}

	// A ROW PROVED ON A KEPT YES whose repository GitHub refused later in the list leaves
	// it too: GitHub's newest word answers every row of the repository. A refusal heard
	// during the list may also be of the person, on every repository (GitHub knowing no such
	// person), so every row left is proved again, a yes still kept costing nothing and one
	// that refusal took away asked again: a row GitHub now refuses, or that ended meanwhile,
	// leaves as well.
	var rows []Access

	for i := range proved {
		if !refusedIn[listed[i]] {
			rows = append(rows, proved[i])
		}
	}

	// EVERY ROW IS PROVED AGAIN, UNTIL A PASS HEARS NO REFUSAL: a refusal heard in the list,
	// or by another request while it was listed, may take away a yes a row stood on, so the
	// last pass, a kept yes costing nothing, is what the list answers on; each pass that
	// hears a refusal leaves a row fewer, so there are at most as many passes as rows. Each
	// row is shown as its last proof read it.
	keeper, keeps := o.ws.(ProofKeeper)
	settledRows := false

	// AT MOST twice a pass a row, and one more: each pass that hears a refusal leaves a row
	// fewer, and a sweep the kept proofs failed is followed by a pass that proves each row anew.
	for pass := 0; pass <= 2*len(proved)+1 && !settledRows; pass++ {
		var (
			next    []Access
			refused bool
		)

		for i := range rows {
			repo := repository{id: rows[i].Workspace.RepositoryID, organisation: rows[i].Workspace.OrganisationID,
				name: strings.ToLower(rows[i].Workspace.Repository)}
			if refusedIn[repo] {
				// GITHUB'S NO for this repository answers its other rows, without asking again.
				refused = true

				continue
			}

			switch again, refusal := o.provedOr429(ctx, rows[i], false, proveCached, workspace.ActionView); {
			case refusal == refuseNoWorkspace:
				refusedIn[repo], refused = true, true
			case refusal == refuseGrantGone:
				refused = true
			case refusal != nil:
				return WorkspaceList{}, refusal
			case !ended && again.Workspace.State.Terminal():
			default:
				next = append(next, again)
			}
		}

		rows = next

		// A PASS THAT HEARD NO REFUSAL is held, in one sweep that asks GitHub nothing, to what
		// is kept: a refusal another request heard while it passed sends the list round again.
		settledRows = len(rows) == 0 || !refused && (!keeps || keptAll(keeper, rows))
	}

	if !settledRows {
		return WorkspaceList{}, refuseGranteeUnproved
	}

	out.Workspaces = make([]WorkspaceResponse, 0, len(rows))
	for i := range rows {
		out.Workspaces = append(out.Workspaces, o.response(&rows[i], nil))
	}

	return out, nil
}

// keptAll says every row's yes is still kept and stands.
func keptAll(keeper ProofKeeper, rows []Access) bool {
	for i := range rows {
		if !keeper.ProofKept(rows[i].Workspace, rows[i].Person, rows[i].ProvedWriter) {
			return false
		}
	}

	return true
}

// response is ws as a's person is shown it: their role, and to its owner its shares.
func (o *WorkspaceOps) response(a *Access, shares []workspace.Share) WorkspaceResponse {
	r := workspaceResponse(&a.Workspace)
	r.Role = a.Basis

	if !a.Owner() {
		return granteeResponse(&r)
	}

	r.Shares = make([]apiwire.WorkspaceShare, 0, len(shares))
	for i := range shares {
		r.Shares = append(r.Shares, shareResponse(&shares[i]))
	}

	return r
}

// granteeResponse is what of the owner's answer r a person a share names is shown, field by
// field, so a field added later is the owner's alone until it is named here. Not shown:
// a fork's source, which is another workspace; the conversation and the home, which are the
// owner's sign-in; who asked a request; what GitHub or the guest refused the owner, a
// clone's refusal among it, which speaks of the owner's repository token; and why the
// workspace needs recovery, which can speak of the owner's home or token.
func granteeResponse(r *WorkspaceResponse) WorkspaceResponse {
	return WorkspaceResponse{ID: r.ID, Name: r.Name, Repository: r.Repository, Organisation: r.Organisation,
		Owner: r.Owner, Golden: r.Golden, State: r.State, Storage: r.Storage, Request: r.Request,
		RequestedAt: r.RequestedAt, Branch: r.Branch, RemovalGuarded: r.RemovalGuarded,
		Ref: r.Ref, Clone: r.Clone, CheckoutBranch: r.CheckoutBranch,
		IdleWarnedAt: r.IdleWarnedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DestroyedAt: r.DestroyedAt,
		Role: r.Role, Agent: r.Agent}
}

func shareResponse(s *workspace.Share) apiwire.WorkspaceShare {
	return apiwire.WorkspaceShare{Grantee: string(s.Kind), Login: s.GranteeLogin, GitHubID: s.GranteeID,
		Role: string(s.Role), GrantedBy: s.GrantedBy, GrantedAt: stamp(s.GrantedAt), UpdatedAt: stamp(s.UpdatedAt)}
}

// Share shares workspace id, the grant's person's own, with the person req names by
// login, or with everyone GitHub says may write its repository, at req's role: a person
// is named by GitHub's id for the login, and proved able to read the repository (to
// write it for a collaborator) before anything is recorded. Its answer carries the
// notice of what a collaborator may do on the owner's behalf.
func (o *WorkspaceOps) Share(ctx context.Context, g *webauth.Grant, id string, req apiwire.ShareRequest,
) (apiwire.ShareResponse, *Refusal) {
	role := workspace.Role(req.Role)
	if workspace.CheckRole(role) != nil {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"role is viewer or collaborator"}
	}

	// A COLLABORATOR IS CHOSEN DELIBERATELY: what they reach is the owner's, and outlives
	// revoking them, so the owner acknowledges it with each collaborator share.
	if role == workspace.RoleCollaborator && !req.AcknowledgeOwnerAccess {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a collaborator share sets acknowledge_owner_access to true: " + workspace.ShareNotice}
	}

	login, writers := req.Login, req.Writers
	if writers == (login != "") {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a share names one person by login, or the writers, and not both"}
	}

	if !writers && workspace.CheckGranteeLogin(login) != nil {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"the person is named by their GitHub login"}
	}

	ws, owner, refused := o.owned(ctx, g, id, "share it")
	if refused != nil {
		return apiwire.ShareResponse{}, refused
	}

	// A SHARE IS NEW ACCESS TO WHAT THE OWNER HOLDS, so the owner is proved first, now: one
	// GitHub no longer lets write the repository shares it with nobody, and learns nothing
	// of whom GitHub lets.
	switch err := o.ws.ProveGrantee(ctx, ws, owner.ID, true, Ask{Fresh: true, Payer: owner.ID}); {
	case errors.Is(err, ErrNotProved):
		return apiwire.ShareResponse{}, &Refusal{http.StatusForbidden, CodeForbidden,
			"GitHub no longer says you may write to " + ws.Repository + ", so you share it with nobody"}
	case errors.Is(err, ErrTooManyProofs):
		return apiwire.ShareResponse{}, refuseTooManyProofs
	case err != nil:
		return apiwire.ShareResponse{}, &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
			"GitHub could not be asked whether you may still write to " + ws.Repository + "; try again"}
	}

	call := ShareCall{Workspace: ws, Owner: owner, Role: role, Kind: workspace.GranteeWriters}

	if !writers {
		person, err := o.ws.ResolveGrantee(ctx, ws, login)
		worded, isWorded := errors.AsType[*Refusal](err)

		switch {
		case isWorded:
			return apiwire.ShareResponse{}, worded
		case errors.Is(err, ErrTooManyProofs):
			return apiwire.ShareResponse{}, refuseTooManyProofs
		case errors.Is(err, ErrNotProved):
			return apiwire.ShareResponse{}, &Refusal{http.StatusNotFound, CodeNotFound,
				"GitHub knows no person " + login}
		case err != nil:
			return apiwire.ShareResponse{}, &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
				"GitHub could not be asked who " + login + " is; try again"}
		case person == owner.ID:
			return apiwire.ShareResponse{}, &Refusal{http.StatusConflict, CodeConflict,
				"a workspace is its owner's already, and is not shared with them"}
		}

		// PROVED NOW, never from a recent proof: a share is new access.
		// PAID BY THE OWNER WHO ASKED, never the person named: one owner naming another
		// over and over spends their own budget, not the other's.
		err = o.ws.ProveGrantee(ctx, ws, person, role == workspace.RoleCollaborator, Ask{Fresh: true, Payer: owner.ID})

		verb := "read"
		if role == workspace.RoleCollaborator {
			verb = "write to"
		}

		switch {
		case errors.Is(err, ErrTooManyProofs):
			return apiwire.ShareResponse{}, refuseTooManyProofs
		case errors.Is(err, ErrNotProved):
			return apiwire.ShareResponse{}, &Refusal{http.StatusForbidden, CodeForbidden,
				"GitHub does not say " + login + " may " + verb + " " + ws.Repository + ", so it is not shared with them"}
		case err != nil:
			return apiwire.ShareResponse{}, &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
				"GitHub could not be asked whether " + login + " may " + verb + " " + ws.Repository + "; try again"}
		}

		call.Kind, call.GranteeID, call.GranteeLogin = workspace.GranteePerson, person, login
	}

	s, err := o.ws.Share(ctx, call)
	if err != nil {
		return apiwire.ShareResponse{}, asRefusal(err)
	}

	return apiwire.ShareResponse{Workspace: ws.ID, Share: shareResponse(&s), Notice: workspace.ShareNotice}, nil
}

// UnshareCall names the share an owner revokes: a person by the login the share recorded,
// or by GitHub's id, which a login renamed and taken cannot confuse, or the writers'.
type UnshareCall struct {
	Login    string
	GitHubID int64
	Writers  bool
}

// Unshare revokes a share of workspace id, the grant's person's own: the one naming the
// person call names, or the writers share. It asks nothing of GitHub, so nothing GitHub
// says keeps an owner from revoking a share.
func (o *WorkspaceOps) Unshare(ctx context.Context, g *webauth.Grant, id string, call UnshareCall,
) (apiwire.ShareResponse, *Refusal) {
	named := 0
	for _, given := range []bool{call.Login != "", call.GitHubID != 0, call.Writers} {
		if given {
			named++
		}
	}

	if named != 1 || call.GitHubID < 0 {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a share is named by one person's login or GitHub id, or as the writers, and only one of them"}
	}

	login, writers := call.Login, call.Writers
	if login != "" && workspace.CheckGranteeLogin(login) != nil {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"the person is named by their GitHub login"}
	}

	owner, refused := o.owner(g)
	if refused != nil {
		return apiwire.ShareResponse{}, refused
	}

	// THE OWNER BY ID, from the ledger alone: a revocation never waits on GitHub. Anyone
	// else is answered as about a workspace that does not exist, a person it is shared
	// with included, whom revoking their own share is not given.
	ws, refused := o.own(ctx, owner, id)
	if refused != nil {
		return apiwire.ShareResponse{}, refused
	}

	kind := workspace.GranteePerson
	if writers {
		kind = workspace.GranteeWriters
	}

	s, err := o.ws.Unshare(ctx, ws.ID, owner, kind, login, call.GitHubID)
	if err != nil {
		return apiwire.ShareResponse{}, asRefusal(err)
	}

	return apiwire.ShareResponse{Workspace: ws.ID, Share: shareResponse(&s), Revoked: true}, nil
}

// ShareCall is one share asked of the backend, its grantee already proved.
type ShareCall struct {
	Workspace    workspace.Workspace
	Owner        WorkspaceOwner
	Kind         workspace.GranteeKind
	GranteeID    int64
	GranteeLogin string
	Role         workspace.Role
}

// The share routes' handlers.

func (a *API) shareWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req apiwire.ShareRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	out, refused := a.workspaces.Share(r.Context(), g, r.PathValue("id"), req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, out)
}

// unshareWorkspace revokes the share ?login= or ?github_id= names, or ?writers=true, each
// given once.
func (a *API) unshareWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := url.ParseQuery(r.URL.RawQuery)

	var id int64
	if err == nil && len(q["github_id"]) == 1 {
		id, err = workspace.ParseGitHubID(q.Get("github_id"))
	}

	if err != nil || len(q["login"]) > 1 || len(q["github_id"]) > 1 || len(q["writers"]) > 1 ||
		(len(q["writers"]) == 1 && q.Get("writers") != "true") {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a share is named by login or github_id, given once, or by writers=true"})

		return
	}

	out, refused := a.workspaces.Unshare(r.Context(), g, r.PathValue("id"), UnshareCall{Login: q.Get("login"),
		GitHubID: id, Writers: q.Get("writers") == "true"})
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, out)
}
