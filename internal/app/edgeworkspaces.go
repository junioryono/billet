package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// edgeWorkspaces is the API's workspaces over the ledger and the workspace
// controller's request side (#517): a person's own workspaces, created, forked and
// resumed only once the repository's workspaces App proves them able to write, and
// every refusal worded here in billet's words, never GitHub's.
type edgeWorkspaces struct {
	a   *alloc.Allocator
	req *workspacectl.Requests
}

// newEdgeWorkspaces is the edge's workspaces: its own request side, built before
// scheduling as the edge is, and given what proves an owner may write wherever a
// target has a workspaces App, then whatever steers a harness's controller.
func newEdgeWorkspaces(cfg *config.Config, a *alloc.Allocator, steering []workspacectl.Option,
) (*edgeWorkspaces, error) {
	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	var opts []workspacectl.Option
	if anyWorkspacesApp(cfg) {
		opts = append(opts, workspacectl.WithWriteAccess(NewWorkspaceAccess(cfg)))
	}

	req, err := workspacectl.NewRequests(a, block, append(opts, steering...)...)
	if err != nil {
		return nil, err
	}

	return &edgeWorkspaces{a: a, req: req}, nil
}

var _ api.Workspaces = (*edgeWorkspaces)(nil)

func (e *edgeWorkspaces) OfOwner(ctx context.Context, ownerID int64, ended bool, limit int,
) ([]workspace.Workspace, error) {
	return e.a.WorkspacesOfOwner(ctx, ownerID, ended, limit)
}

func (e *edgeWorkspaces) Get(ctx context.Context, id string) (workspace.Workspace, error) {
	ws, err := e.a.Workspace(ctx, id)
	if errors.Is(err, alloc.ErrWorkspaceNotFound) {
		return workspace.Workspace{}, api.ErrNoWorkspace
	}

	return ws, err
}

func (e *edgeWorkspaces) Create(ctx context.Context, owner api.WorkspaceOwner, repository, name, golden string,
) (workspace.Workspace, error) {
	if !e.req.Configured() {
		return workspace.Workspace{}, workspaceRefusal(workspacectl.ErrNotConfigured, repository)
	}

	organisation, _, ok := config.SplitRepository(repository)
	if !ok {
		return workspace.Workspace{}, &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
			Message: "repository is owner/name"}
	}

	if golden == "" {
		g, err := e.newestGolden(ctx, repository)
		if err != nil {
			return workspace.Workspace{}, err
		}
		golden = g
	}

	ws, err := e.req.Create(ctx, workspacectl.CreateRequest{Owner: owner.Login, Organisation: organisation,
		Repository: repository, Name: name, GoldenID: golden, By: owner.Login, OwnerID: owner.ID})

	return ws, workspaceRefusal(err, repository)
}

// newestGolden is the most recently published golden built for repository.
func (e *edgeWorkspaces) newestGolden(ctx context.Context, repository string) (string, error) {
	published, err := e.a.PublishedGoldens(ctx)
	if err != nil {
		return "", err
	}

	var (
		newest string
		at     time.Time
	)

	for i := range published {
		g := &published[i]
		if !strings.EqualFold(g.Scope, repository) {
			continue
		}

		when, err := time.Parse(time.RFC3339Nano, g.PublishedAt)
		if err != nil {
			continue
		}

		if newest == "" || when.After(at) {
			newest, at = g.ID, when
		}
	}

	if newest == "" {
		return "", &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
			Message: "no golden of " + repository + " is published; an operator builds one with " +
				"`billet workspaces goldens build`"}
	}

	return newest, nil
}

func (e *edgeWorkspaces) Fork(ctx context.Context, owner api.WorkspaceOwner, sourceID, name, branch string,
) (workspace.Workspace, error) {
	source, err := e.Get(ctx, sourceID)
	if err != nil {
		return workspace.Workspace{}, err
	}

	ws, err := e.req.Fork(ctx, sourceID, name, branch, owner.Login)

	return ws, workspaceRefusal(err, source.Repository)
}

func (e *edgeWorkspaces) Resume(ctx context.Context, id, by string) error {
	ws, err := e.Get(ctx, id)
	if err != nil {
		return err
	}

	return workspaceRefusal(e.req.Resume(ctx, id, by), ws.Repository)
}

func (e *edgeWorkspaces) Request(ctx context.Context, id string, req workspace.Request, by string) error {
	return workspaceRefusal(e.req.Request(ctx, id, req, by), "")
}

// workspaceRefusal is a request's error as the person is told it. A refusal of
// GitHub's is said in billet's words and names the repository the person asked
// about; GitHub not answering is could-not-tell; a refusal of the ledger's is its
// own words, which name only what the request did; and anything else stays an
// error the API answers as could-not-tell.
func workspaceRefusal(err error, repository string) error {
	refuse := func(status int, code, words string) error {
		return &api.Refusal{Status: status, Code: code, Message: words}
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspacectl.ErrNotConfigured):
		return refuse(http.StatusNotImplemented, api.CodeNotOffered,
			"this control plane runs no workspaces (server.workspaces is not configured)")
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return refuse(http.StatusNotImplemented, api.CodeNotOffered,
			"this control plane cannot prove who may write to a repository: no target has a workspaces App")
	case errors.Is(err, workspacectl.ErrNotTheOwner):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"GitHub resolves the login you signed in as to another user; sign in again")
	case errors.Is(err, workspacectl.ErrNotProved) && errors.Is(err, github.ErrNoWriteAccess):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"GitHub does not say you may write to "+repository)
	case errors.Is(err, workspacectl.ErrNotProved) && (errors.Is(err, github.ErrNotCovered) ||
		errors.Is(err, github.ErrOutsideTarget) || errors.Is(err, ErrNoWorkspacesApp)):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"no workspaces App of this deployment reaches "+repository)
	case errors.Is(err, workspacectl.ErrNotProved):
		return refuse(http.StatusServiceUnavailable, api.CodeUnavailable,
			"GitHub could not be asked whether you may write to "+repository+"; try again")
	case errors.Is(err, alloc.ErrWorkspaceNotFound):
		return api.ErrNoWorkspace
	case errors.Is(err, alloc.ErrGoldenNotFound):
		return refuse(http.StatusConflict, api.CodeConflict, "no such golden")
	case errors.Is(err, alloc.ErrNoCapacity):
		return refuse(http.StatusConflict, api.CodeConflict,
			"no host that runs workspaces has room for this one now; try again later")
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		return refuse(http.StatusConflict, api.CodeConflict, ledgerWords(err))
	}

	return err
}

// ledgerWords is a ledger refusal's own words, without the package's prefix.
func ledgerWords(err error) string {
	words := strings.TrimPrefix(err.Error(), alloc.ErrWorkspaceRefused.Error()+": ")

	return strings.TrimPrefix(words, "workspace: ")
}

// edgeTokens is the edge's token store over the ledger.
type edgeTokens struct{ a *alloc.Allocator }

var _ edge.TokenStore = edgeTokens{}

func (s edgeTokens) Create(ctx context.Context, t edge.NewToken) error {
	return s.a.CreateEdgeToken(ctx, alloc.NewEdgeToken{ID: t.ID, AccessHash: t.AccessHash,
		AccessExpiresAt: t.AccessExpiresAt, RefreshHash: t.RefreshHash, ClientID: t.ClientID,
		ClientName: t.ClientName, RedirectOrigin: t.RedirectOrigin, GrantType: t.GrantType, Resource: t.Resource,
		Scope: t.Scope, Subject: t.Subject, SubjectID: t.SubjectID, DisplayName: t.DisplayName,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt})
}

func tokenFrom(t *alloc.EdgeToken) edge.Token {
	return edge.Token{ID: t.ID, AccessExpiresAt: t.AccessExpiresAt, ClientID: t.ClientID, ClientName: t.ClientName,
		RedirectOrigin: t.RedirectOrigin, GrantType: t.GrantType, Resource: t.Resource, Scope: t.Scope,
		Subject: t.Subject, SubjectID: t.SubjectID, DisplayName: t.DisplayName, CreatedAt: t.CreatedAt,
		ExpiresAt: t.ExpiresAt, EndedAt: t.EndedAt}
}

func noToken(err error) error {
	if errors.Is(err, alloc.ErrEdgeTokenNotFound) {
		return edge.ErrNoToken
	}

	return err
}

func (s edgeTokens) ByAccess(ctx context.Context, accessHash string) (edge.Token, error) {
	t, err := s.a.EdgeTokenByAccess(ctx, accessHash)
	if err != nil {
		return edge.Token{}, noToken(err)
	}

	return tokenFrom(&t), nil
}

func (s edgeTokens) ByRefresh(ctx context.Context, refreshHash string) (edge.Token, bool, error) {
	t, current, err := s.a.EdgeTokenByRefresh(ctx, refreshHash)
	if err != nil {
		return edge.Token{}, false, noToken(err)
	}

	return tokenFrom(&t), current, nil
}

func (s edgeTokens) ByID(ctx context.Context, id string) (edge.Token, error) {
	t, err := s.a.EdgeToken(ctx, id)
	if err != nil {
		return edge.Token{}, noToken(err)
	}

	return tokenFrom(&t), nil
}

func (s edgeTokens) Rotate(ctx context.Context, id, presentedHash string, r edge.Rotation, now time.Time,
) (bool, error) {
	return s.a.RotateEdgeToken(ctx, id, presentedHash, alloc.Rotation(r), now)
}

func (s edgeTokens) End(ctx context.Context, id, why, by string) (bool, error) {
	return s.a.EndEdgeToken(ctx, id, alloc.EdgeTokenEnd(why), by)
}

func (s edgeTokens) EndOfPerson(ctx context.Context, subjectID, why, by string) (int64, error) {
	return s.a.EndEdgeTokensOfID(ctx, subjectID, alloc.EdgeTokenEnd(why), by)
}

func (s edgeTokens) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]edge.EndedSession, error) {
	rows, err := s.a.EdgeTokensEndedSince(ctx, since, afterID, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, edge.EndedSession{ID: r.ID, EndedAt: r.EndedAt})
	}

	return out, nil
}

func (s edgeTokens) Forget(ctx context.Context, before time.Time) (int64, error) {
	return s.a.ForgetEdgeTokensBefore(ctx, before)
}
