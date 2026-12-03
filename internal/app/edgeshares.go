package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A workspace's shares as the API's backend keeps and proves them (#1322): the rows are
// the ledger's, and a grantee is proved through the workspaces App the workspace
// controller's request side asks, whose proofs a short cache keeps.

// grantProofLife is how long GitHub's word that a person may read, or write, a
// repository answers again without asking: as long as a session's grant is trusted
// before it is rechecked (ADR-036's authorization_recheck default). Only a yes is kept;
// a refusal and could-not-tell are asked again every time.
const grantProofLife = 5 * time.Minute

// grantProofsHeld bounds the proofs kept at once; past it, the oldest are forgotten
// first only by being asked again, since the cache is cleared whole when full.
const grantProofsHeld = 4096

// grantProofKey is one proof: who, of which repository by GitHub's id, and whether it
// proved writing.
type grantProofKey struct {
	person, repository int64
	write              bool
}

// grantProofs is the proofs GitHub gave lately.
type grantProofs struct {
	mu   sync.Mutex
	held map[grantProofKey]time.Time
}

// fresh says a proof of k was given less than grantProofLife before now.
func (p *grantProofs) fresh(k grantProofKey, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	at, ok := p.held[k]

	return ok && now.Sub(at) < grantProofLife && !now.Before(at)
}

// keep records GitHub's yes for k at now.
func (p *grantProofs) keep(k grantProofKey, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.held == nil || len(p.held) >= grantProofsHeld {
		p.held = make(map[grantProofKey]time.Time)
	}

	p.held[k] = now
}

func (e *edgeWorkspaces) Shares(ctx context.Context, id string) ([]workspace.Share, error) {
	return e.a.WorkspaceShares(ctx, id)
}

func (e *edgeWorkspaces) SharedWith(ctx context.Context, person int64, ended bool, limit int,
) ([]workspace.Workspace, error) {
	return e.a.WorkspacesSharedWith(ctx, person, ended, limit)
}

// refuseNoGranteeProof is a control plane that cannot ask GitHub about a grantee: no
// target's workspaces App serves workspaces, or none reaches the repository.
var refuseNoGranteeProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
	Message: "this control plane cannot prove who may see a repository: no target has a workspaces App"}

// ResolveGrantee names login by GitHub's id through the workspaces App serving ws's
// repository: a login GitHub knows nobody by is api.ErrNotProved, a repository no App
// reaches a refusal in billet's words, and anything else could-not-tell.
func (e *edgeWorkspaces) ResolveGrantee(ctx context.Context, ws workspace.Workspace, login string) (int64, error) {
	id, err := e.req.ResolveGrantee(ctx, ws, login)

	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return 0, refuseNoGranteeProof
	case errors.Is(err, github.ErrNotCovered) || errors.Is(err, github.ErrOutsideTarget) ||
		errors.Is(err, ErrNoWorkspacesApp):
		return 0, &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
			Message: "no workspaces App of this deployment reaches " + ws.Repository}
	case errors.Is(err, github.ErrNoWriteAccess):
		return 0, fmt.Errorf("%w: %w", api.ErrNotProved, err)
	}

	return 0, err
}

// ProveGrantee proves person able to read ws's repository, or to write it when write,
// through the workspace controller's request side, a recent yes answering unless fresh.
// GitHub's refusal, and a repository nothing here can ask about, are api.ErrNotProved:
// what cannot be proved gives nobody access.
func (e *edgeWorkspaces) ProveGrantee(ctx context.Context, ws workspace.Workspace, person int64, write, fresh bool,
) error {
	key := grantProofKey{person: person, repository: ws.RepositoryID, write: write}

	if !fresh && ws.RepositoryID > 0 && e.proofs.fresh(key, e.now()) {
		return nil
	}

	asked := e.now()
	err := e.req.ProveGrantee(ctx, ws, person, write)

	switch {
	case err == nil:
		e.proofs.keep(key, asked)

		return nil
	case grantRefused(err):
		return fmt.Errorf("%w: %w", api.ErrNotProved, err)
	}

	return err
}

// grantRefused says a grantee's proof failed for a reason that is an answer: GitHub's
// refusal, a repository no workspaces App here reaches, no App at all, or a workspace
// whose ids were never recorded. Anything else is could-not-tell.
func grantRefused(err error) bool {
	switch {
	case github.Undecided(err):
		return false
	case errors.Is(err, github.ErrNoWriteAccess), errors.Is(err, github.ErrNoReadAccess),
		errors.Is(err, github.ErrNotCovered), errors.Is(err, github.ErrOutsideTarget),
		errors.Is(err, ErrNoWorkspacesApp), errors.Is(err, workspacectl.ErrNoWriteProof):
		return true
	}

	return errors.Is(err, alloc.ErrWorkspaceRefused) && !errors.Is(err, workspacectl.ErrNotProved)
}

func (e *edgeWorkspaces) Share(ctx context.Context, call api.ShareCall) (workspace.Share, error) {
	s, err := e.a.ShareWorkspace(ctx, alloc.ShareRequest{WorkspaceID: call.Workspace.ID, OwnerID: call.Owner.ID,
		Owner: call.Owner.Login, Kind: call.Kind, GranteeID: call.GranteeID, GranteeLogin: call.GranteeLogin,
		Role: call.Role})

	return s, shareError(err)
}

func (e *edgeWorkspaces) Unshare(ctx context.Context, id string, owner api.WorkspaceOwner, kind workspace.GranteeKind,
	login string,
) (workspace.Share, error) {
	s, err := e.a.UnshareWorkspace(ctx, alloc.UnshareRequest{WorkspaceID: id, OwnerID: owner.ID, Actor: owner.Login,
		Kind: kind, GranteeLogin: login})

	return s, shareError(err)
}

// shareError is a share's ledger error as the person is told it.
func shareError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, alloc.ErrWorkspaceNotFound):
		return api.ErrNoWorkspace
	case errors.Is(err, alloc.ErrShareNotFound):
		return api.ErrNoShare
	case errors.Is(err, alloc.ErrShareRefused):
		words := strings.TrimPrefix(err.Error(), alloc.ErrShareRefused.Error()+": ")

		return &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
			Message: strings.TrimPrefix(words, "workspace: ")}
	}

	return err
}
