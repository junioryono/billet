package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// ErrNoWorkspacesApp is a repository whose target has no workspaces_app, or that
// no target serves: nothing can prove its owner may write, so nothing is created or
// minted for it.
var ErrNoWorkspacesApp = errors.New("no target's workspaces App serves this repository")

// ResolveWorkspacesAppKey reads a target's workspaces App key (#512), through the
// validating reader the runner App's file key goes through. Under a token broker or
// the identity store there is none yet (#991), which config refuses at load and
// this refuses again for a config that never went through it.
func ResolveWorkspacesAppKey(cfg *config.Config, target config.GitHubTarget) (github.AppKey, error) {
	w := target.WorkspacesApp
	if w == nil {
		return nil, fmt.Errorf("target %s has no workspaces_app", target.Name)
	}

	if cfg.Server != nil && (cfg.Server.TokenBroker != nil || cfg.Server.IdentityBackendKind() == config.IdentitySSM) {
		return nil, fmt.Errorf("target %s's workspaces App key is kept only in a file under the file identity "+
			"backend so far (%s)", target.Name, config.WorkspacesAppKeyFollowUp)
	}

	return github.ReadPrivateKeyFile(w.PrivateKeyPath)
}

// NewWorkspaceTokensFor is a target's workspaces App, its key read now: the one
// constructor of github.WorkspaceTokens a control plane uses. It is called per
// proof and per mint, never at startup, so a key that is absent refuses workspaces
// and nothing else.
func NewWorkspaceTokensFor(cfg *config.Config, target config.GitHubTarget) (github.WorkspaceTokens, error) {
	key, err := ResolveWorkspacesAppKey(cfg, target)
	if err != nil {
		return github.WorkspaceTokens{}, err
	}

	return github.NewWorkspaceTokensAt(GitHubAPIBase, GitHubTargetOf(target), target.WorkspacesApp.AppID,
		target.WorkspacesApp.InstallationID, key), nil
}

// WorkspacesTargetFor is the target whose workspaces App serves repository: a
// repository target naming it exactly, before an organisation target owning it,
// as GitHub's own scopes nest. A repository no target serves, or whose target has
// no workspaces App, is ErrNoWorkspacesApp.
func WorkspacesTargetFor(cfg *config.Config, repository string) (config.GitHubTarget, error) {
	owner, _, ok := config.SplitRepository(repository)
	if !ok {
		return config.GitHubTarget{}, fmt.Errorf("%q is not a repository as owner/name", repository)
	}

	var byOwner *config.GitHubTarget

	for _, t := range cfg.GitHubTargets() {
		switch {
		case t.IsRepository() && strings.EqualFold(t.Repository, repository):
			if t.WorkspacesApp == nil {
				return config.GitHubTarget{}, fmt.Errorf("%w: target %s serves %s and has no workspaces_app",
					ErrNoWorkspacesApp, t.Name, repository)
			}

			return t, nil
		case !t.IsRepository() && strings.EqualFold(t.Org, owner) && byOwner == nil:
			byOwner = &t
		}
	}

	switch {
	case byOwner == nil:
		return config.GitHubTarget{}, fmt.Errorf("%w: no target serves %s", ErrNoWorkspacesApp, repository)
	case byOwner.WorkspacesApp == nil:
		return config.GitHubTarget{}, fmt.Errorf("%w: target %s serves %s and has no workspaces_app",
			ErrNoWorkspacesApp, byOwner.Name, repository)
	}

	return *byOwner, nil
}

// WorkspaceAccess is the control plane's proof that a workspace's owner may write,
// and the mint of a workspace's repository token after it, through whichever
// target's workspaces App serves the repository (ADR-017, #512).
type WorkspaceAccess struct {
	cfg *config.Config
}

// The controller's proof is this; it fails the build if it stops being one.
var _ workspacectl.WriteAccess = WorkspaceAccess{}

// NewWorkspaceAccess is the workspaces Apps cfg declares, read when asked.
func NewWorkspaceAccess(cfg *config.Config) WorkspaceAccess { return WorkspaceAccess{cfg: cfg} }

// ProveNewOwner resolves a new workspace's owner and organisation to GitHub's ids
// and proves the owner may write to repository.
func (a WorkspaceAccess) ProveNewOwner(ctx context.Context, owner, organisation, repository string,
) (int64, int64, error) {
	tokens, err := a.tokensFor(repository)
	if err != nil {
		return 0, 0, err
	}

	req, err := tokens.ResolveWorkspaceRequest(ctx, repository, owner)
	if err != nil {
		return 0, 0, err
	}

	// THE ORGANISATION IS THE REPOSITORY'S OWNER: CheckOwner held the logins to that,
	// and the id the resolution read is what the workspace records.
	if repoOwner, _, _ := config.SplitRepository(repository); !strings.EqualFold(repoOwner, organisation) {
		return 0, 0, fmt.Errorf("%s is not in organisation %s", repository, organisation)
	}

	if _, err := tokens.ProveWriteAccess(ctx, req); err != nil {
		return 0, 0, err
	}

	return req.UserID, req.OrgID, nil
}

// ProveOwner proves, by the ids a workspace recorded, that its owner may still write.
func (a WorkspaceAccess) ProveOwner(ctx context.Context, repository string, ownerID, organisationID int64) error {
	tokens, err := a.tokensFor(repository)
	if err != nil {
		return err
	}

	_, err = tokens.ProveWriteAccess(ctx, github.WorkspaceRequest{Repository: repository, OrgID: organisationID,
		UserID: ownerID})

	return err
}

// Mint proves a workspace's owner may still write and mints its repository token,
// what a launch puts in the guest's metadata and every renewal replaces there
// before github.RepositoryTokenRenewal is left on the last.
func (a WorkspaceAccess) Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	tokens, err := a.tokensFor(ws.Repository)
	if err != nil {
		return github.RepositoryToken{}, err
	}

	return tokens.Mint(ctx, github.WorkspaceRequest{Repository: ws.Repository, OrgID: ws.OrganisationID,
		UserID: ws.OwnerID})
}

// Revoke ends a workspace's repository token at GitHub, for a workspace destroyed
// or an owner a renewal no longer proves.
func (a WorkspaceAccess) Revoke(ctx context.Context, tok github.RepositoryToken) error {
	tokens, err := a.tokensFor(tok.Repository)
	if err != nil {
		return err
	}

	return tokens.Revoke(ctx, tok)
}

func (a WorkspaceAccess) tokensFor(repository string) (github.WorkspaceTokens, error) {
	target, err := WorkspacesTargetFor(a.cfg, repository)
	if err != nil {
		return github.WorkspaceTokens{}, err
	}

	return NewWorkspaceTokensFor(a.cfg, target)
}

// GuestRepositoryToken is a minted token as the guest's metadata carries it: the one
// place a github.RepositoryToken becomes agentauth's, so internal/github stays free
// of the guest's words and nothing else hand-rolls the conversion.
func GuestRepositoryToken(tok github.RepositoryToken) agentauth.RepositoryToken {
	return agentauth.RepositoryToken{Repository: tok.Repository, Token: agentauth.Secret(tok.Bearer()),
		Expiration: tok.ExpiresAt()}
}

// anyWorkspacesApp reports whether some target declares a workspaces App.
func anyWorkspacesApp(cfg *config.Config) bool {
	for _, t := range cfg.GitHubTargets() {
		if t.WorkspacesApp != nil {
			return true
		}
	}

	return false
}
