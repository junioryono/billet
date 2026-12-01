package app

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// secretProofs is what proves who may declare a workspace secret, through the
// workspaces App serving the repository: WorkspaceAccess in a deployment.
type secretProofs interface {
	ResolveRef(ctx context.Context, repository string) (github.RepositoryRef, error)
	ProveAdmin(ctx context.Context, ref github.RepositoryRef, userID int64) error
	ProveWriter(ctx context.Context, ref github.RepositoryRef, userID int64) error
}

// edgeSecrets is the API's workspace secrets over the ledger (#1008, ADR-043): the
// proofs through the repository's workspaces App, each value sealed here through the
// deployment's ring before the ledger's transaction, and every refusal worded in
// billet's words, never GitHub's.
type edgeSecrets struct {
	cfg    *config.Config
	a      *alloc.Allocator
	proofs secretProofs
}

// newEdgeSecrets is the edge's workspace secrets, or none where no target has a
// workspaces App, since nothing could then prove who may declare one.
func newEdgeSecrets(cfg *config.Config, a *alloc.Allocator) api.Secrets {
	if !anyWorkspacesApp(cfg) {
		return nil
	}

	return &edgeSecrets{cfg: cfg, a: a, proofs: NewWorkspaceAccess(cfg)}
}

var _ api.Secrets = (*edgeSecrets)(nil)

// proofError is a proof's error as the API reads it: GitHub's refusal, a repository
// nothing here reaches, or could-not-tell, kept as it was.
func proofError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, github.ErrNotAdmin) || errors.Is(err, github.ErrNoWriteAccess):
		return api.ErrNotProved
	case errors.Is(err, github.ErrNotCovered) || errors.Is(err, github.ErrOutsideTarget) ||
		errors.Is(err, ErrNoWorkspacesApp):
		return api.ErrNoRepository
	}

	return err
}

func (e *edgeSecrets) Resolve(ctx context.Context, repository string) (api.SecretRepository, error) {
	if _, _, ok := config.SplitRepository(repository); !ok {
		return api.SecretRepository{}, api.ErrNoRepository
	}

	ref, err := e.proofs.ResolveRef(ctx, repository)
	if err != nil {
		return api.SecretRepository{}, proofError(err)
	}

	return api.SecretRepository{ID: ref.ID, OwnerID: ref.OwnerID, Name: ref.FullName}, nil
}

func refOf(r api.SecretRepository) github.RepositoryRef {
	return github.RepositoryRef{ID: r.ID, OwnerID: r.OwnerID, FullName: r.Name}
}

func (e *edgeSecrets) ProveAdmin(ctx context.Context, r api.SecretRepository, userID int64) error {
	return proofError(e.proofs.ProveAdmin(ctx, refOf(r), userID))
}

func (e *edgeSecrets) ProveWriter(ctx context.Context, r api.SecretRepository, userID int64) error {
	return proofError(e.proofs.ProveWriter(ctx, refOf(r), userID))
}

// secretError is an action's error as the person is told it.
func secretError(err error) error {
	refuse := func(status int, code, words string) error {
		return &api.Refusal{Status: status, Code: code, Message: words}
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, alloc.ErrSecretNotFound):
		return api.ErrNoSecret
	case errors.Is(err, alloc.ErrNoSealingKey):
		return refuse(http.StatusServiceUnavailable, api.CodeUnavailable,
			"this deployment holds no sealing key yet; an operator makes one with `billet sealing key init`")
	case errors.Is(err, alloc.ErrSecretValueMoved):
		return refuse(http.StatusConflict, api.CodeConflict,
			"the workspace secret changed while its value was sealed; try again")
	case errors.Is(err, alloc.ErrSecretReachMoved):
		return refuse(http.StatusConflict, api.CodeConflict,
			"the repositories the secret reaches changed while yours were proved; read it and try again")
	case errors.Is(err, alloc.ErrSecretRefused):
		return refuse(http.StatusConflict, api.CodeConflict, secretLedgerWords(err))
	}

	return err
}

// secretLedgerWords is a ledger refusal's own words, without the packages' prefixes.
func secretLedgerWords(err error) string {
	words := strings.TrimPrefix(err.Error(), alloc.ErrSecretRefused.Error()+": ")

	return strings.TrimPrefix(words, "workspacesecret: ")
}

func (e *edgeSecrets) Declare(ctx context.Context, req alloc.DeclareSecretRequest) (alloc.WorkspaceSecret, error) {
	s, err := e.a.DeclareSecret(ctx, req)

	return s, secretError(err)
}

func (e *edgeSecrets) Get(ctx context.Context, id string) (alloc.WorkspaceSecret, error) {
	s, err := e.a.WorkspaceSecret(ctx, id)

	return s, secretError(err)
}

func (e *edgeSecrets) Repositories(ctx context.Context, id string) ([]alloc.SecretRepository, error) {
	repos, err := e.a.SecretRepositories(ctx, id)

	return repos, secretError(err)
}

func (e *edgeSecrets) List(ctx context.Context, scope workspacesecret.Scope, limit int,
) ([]alloc.WorkspaceSecret, error) {
	return e.a.ListWorkspaceSecrets(ctx, &scope, limit)
}

// SetValue seals through a ring read for this request, so a key rotated by an
// operator's command since the edge started is the one used.
func (e *edgeSecrets) SetValue(ctx context.Context, id string, v workspacesecret.Value, by string) (int64, error) {
	deployment, err := SealingDeployment(e.cfg)
	if err != nil {
		return 0, err
	}

	version, err := SealSecretValue(ctx, e.a, SealingRing(ctx, e.cfg, deployment, e.a), id, v, by)

	return version, secretError(err)
}

func (e *edgeSecrets) Remove(ctx context.Context, id, by string) (alloc.WorkspaceSecret, error) {
	s, err := e.a.RemovedSecret(ctx, id, by)

	return s, secretError(err)
}

func (e *edgeSecrets) SetRepositories(ctx context.Context, id string, prior, repos []alloc.SecretRepository,
	by string,
) (alloc.WorkspaceSecret, []alloc.SecretRepository, error) {
	s, reach, err := e.a.ReplaceSecretRepositories(ctx, id, prior, repos, by)

	return s, reach, secretError(err)
}

func (e *edgeSecrets) RecordRefusal(ctx context.Context, scope workspacesecret.Scope,
	target workspacesecret.TargetKind, name, by, why string,
) error {
	return e.a.RecordSecretRefusal(ctx, scope, target, name, by, why)
}
