package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"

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

// Access is how a grant's person reaches one workspace: as its owner, or by a share
// at Basis (viewer or collaborator). ProvedWriter says GitHub was asked, and said, that
// they may write its repository, which is what a writers share asks of them.
type Access struct {
	Workspace    workspace.Workspace
	Person       int64
	Basis        string
	ProvedWriter bool
}

// Owner says the access is the workspace's owner's.
func (a Access) Owner() bool { return a.Basis == workspace.BasisOwner }

// Holds says the shares s still give the access's person what it needs to do act,
// without asking GitHub again: the owner always; a person by a share naming them at a
// role that permits act, or by the writers share when they were proved a writer.
func (a Access) Holds(shares []workspace.Share, act workspace.Action) bool {
	if a.Owner() {
		return true
	}

	s := workspace.SharedWith(shares, a.Person)

	return s.Named.Permits(act) || (a.ProvedWriter && s.Writers.Permits(act))
}

// Proof freshness: an API read may take a recent proof, and a terminal asks GitHub
// every time.
const (
	proveCached = false
	proveFresh  = true
)

var (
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
func (o *WorkspaceOps) access(ctx context.Context, g *webauth.Grant, id string, act workspace.Action, fresh bool,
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

	switch {
	case s.Named == "" && s.Writers == "":
		return Access{}, refuseNoWorkspace
	case s.Named.Permits(act) && act == workspace.ActionView:
		// A NAMED PERSON SEES IT while GitHub says they may read its repository.
		return o.proved(ctx, ws, person.ID, s.Named, false, fresh)
	case s.Named.Permits(act) || s.Writers.Permits(act):
		// A TERMINAL, AND ANYTHING THE WRITERS SHARE GIVES, is a writer's.
		role := s.Named
		if !role.Permits(act) || s.Writers == workspace.RoleCollaborator {
			role = s.Writers
		}

		a, refused := o.proved(ctx, ws, person.ID, role, true, fresh)

		switch {
		case refused != refuseNoWorkspace || act == workspace.ActionView || s.Named == "":
			return a, refused
		case s.Named.Permits(act):
			// A NAMED PERSON WHO LOST WRITE is told so: they know it is shared with them.
			return Access{}, refuseGranteeLostWrite
		}
	}

	// SHARED WITH THEM, BUT NOT FOR THIS: said only once their sight of it is proved.
	sight, refused := o.access(ctx, g, id, workspace.ActionView, fresh)
	if refused != nil {
		return Access{}, refused
	}

	return Access{}, refuseNotTheirs(sight.Basis, "attach a terminal")
}

// proved is the access a share gives person at role once GitHub says they may read ws's
// repository, or write it when write.
func (o *WorkspaceOps) proved(ctx context.Context, ws workspace.Workspace, person int64, role workspace.Role,
	write, fresh bool,
) (Access, *Refusal) {
	err := o.ws.ProveGrantee(ctx, ws, person, write, fresh)

	switch {
	case errors.Is(err, ErrNotProved):
		return Access{}, refuseNoWorkspace
	case err != nil:
		return Access{}, refuseGranteeUnproved
	}

	return Access{Workspace: ws, Person: person, Basis: string(role), ProvedWriter: write}, nil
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
	person, refused := o.owner(g)
	if refused != nil {
		return WorkspaceList{}, refused
	}

	list, err := o.ws.SharedWith(ctx, person.ID, ended, workspacesListed)
	if err != nil {
		return WorkspaceList{}, refuseUnreadable
	}

	out := WorkspaceList{Workspaces: make([]WorkspaceResponse, 0, len(list))}

	for i := range list {
		ws := &list[i]

		// THE ROW'S OWN SHARES DECIDE, whatever the backend was asked.
		shares, err := o.ws.Shares(ctx, ws.ID)
		if err != nil {
			return WorkspaceList{}, refuseUnreadable
		}

		named := workspace.SharedWith(shares, person.ID).Named
		if named == "" || ws.OwnerID == person.ID {
			continue
		}

		a, refused := o.proved(ctx, *ws, person.ID, named, false, proveCached)

		switch {
		case refused == refuseNoWorkspace:
			continue
		case refused != nil:
			return WorkspaceList{}, refused
		}

		out.Workspaces = append(out.Workspaces, o.response(&a, nil))
	}

	return out, nil
}

// response is ws as a's person is shown it: their role, and to its owner its shares.
func (o *WorkspaceOps) response(a *Access, shares []workspace.Share) WorkspaceResponse {
	r := workspaceResponse(&a.Workspace)
	r.Role = a.Basis

	if a.Owner() {
		r.Shares = make([]apiwire.WorkspaceShare, 0, len(shares))
		for i := range shares {
			r.Shares = append(r.Shares, shareResponse(&shares[i]))
		}
	}

	return r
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

	call := ShareCall{Workspace: ws, Owner: owner, Role: role, Kind: workspace.GranteeWriters}

	if !writers {
		person, err := o.ws.ResolveGrantee(ctx, ws, login)
		worded, isWorded := errors.AsType[*Refusal](err)

		switch {
		case isWorded:
			return apiwire.ShareResponse{}, worded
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
		err = o.ws.ProveGrantee(ctx, ws, person, role == workspace.RoleCollaborator, proveFresh)

		verb := "read"
		if role == workspace.RoleCollaborator {
			verb = "write to"
		}

		switch {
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

// Unshare revokes a share of workspace id, the grant's person's own: the one naming
// login, by the login it recorded, or the writers share. It asks nothing of GitHub, so
// nothing GitHub says keeps an owner from revoking a share.
func (o *WorkspaceOps) Unshare(ctx context.Context, g *webauth.Grant, id, login string, writers bool,
) (apiwire.ShareResponse, *Refusal) {
	if writers == (login != "") {
		return apiwire.ShareResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a share is named by one person's login, or as the writers, and not both"}
	}

	if !writers && workspace.CheckGranteeLogin(login) != nil {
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

	s, err := o.ws.Unshare(ctx, ws.ID, owner, kind, login)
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

// unshareWorkspace revokes the share ?login= names, or ?writers=true, each given once.
func (a *API) unshareWorkspace(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["login"]) > 1 || len(q["writers"]) > 1 ||
		(len(q["writers"]) == 1 && q.Get("writers") != "true") {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a share is named by login, given once, or by writers=true"})

		return
	}

	out, refused := a.workspaces.Unshare(r.Context(), g, r.PathValue("id"), q.Get("login"),
		q.Get("writers") == "true")
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, out)
}
