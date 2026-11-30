package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/scaleset"
)

// githubTarget is a config target as the github package sees it.
func GitHubTargetOf(t config.GitHubTarget) github.Target {
	if t.IsRepository() {
		return github.RepositoryTarget(t.Owner(), t.RepositoryName())
	}

	return github.OrganizationTarget(t.Org)
}

// ActionsAccessOf is how much of the `actions` permission a target's App must
// hold under this config, the one answer `billet check` and a startup failure's
// diagnosis both ask. Re-running a job needs write, which includes the read a
// cache publication, an alert rule naming a branch or a step, and an SSH attach
// reading who triggered a run's attempt need. A rule is not scoped to a target, so
// one that reads GitHub's records asks it of every target.
func ActionsAccessOf(cfg *config.Config, name string) github.ActionsAccess {
	switch {
	case cfg.TargetNeedsActionsWrite(name):
		return github.ActionsWrite
	case cfg.TargetNeedsRunEvidence(name), cfg.AlertsNeedRunRecords(), cfg.TargetAttachesOverSSH(name):
		return github.ActionsRead
	default:
		return github.ActionsNone
	}
}

// InstallationActionsAccessOf is how much of the `actions` permission the INSTALLATION a
// target's App is installed as must hold: the most any target that App serves
// needs, because one installation is one grant. A token's own need is
// ActionsAccessOf, which KeyTokenScope holds a shared App's tokens to; what
// verifies an installation asks this.
func InstallationActionsAccessOf(cfg *config.Config, name string) github.ActionsAccess {
	most := ActionsAccessOf(cfg, name)

	for _, t := range cfg.AppSharers(name) {
		most = max(most, ActionsAccessOf(cfg, t.Name))
	}

	return most
}

// KeyTokenScope is what a token billet mints with the key for a target asks for:
// a repository target's one repository, and, where the App's installation holds
// `actions: write` for another target's re-runs and this target does not re-run,
// billet's permissions with `actions: read`.
//
// READ, NOT NONE, AND ONLY THEN. The installation was verified to hold exactly
// write there, so asking read is a narrowing GitHub grants; a deployment reads
// GitHub's job records with it whether or not a tier asked. Anywhere else the
// permissions stay the installation's, because asking for one the installation
// lacks fails the mint, and an `actions: read` billet tolerates on an App is not
// one any config asks for.
func KeyTokenScope(cfg *config.Config, target config.GitHubTarget) github.TokenScope {
	scope := github.RepositoryScope(GitHubTargetOf(target))

	if target.IsRepository() && InstallationActionsAccessOf(cfg, target.Name) == github.ActionsWrite &&
		ActionsAccessOf(cfg, target.Name) < github.ActionsWrite {
		scope.Permissions = github.Permissions(github.ScopeRepository, github.ActionsRead)
	}

	return scope
}

// describeGitHubTarget names a target the way an operator reads it: its scope and
// its GitHub path.
func DescribeGitHubTarget(t config.GitHubTarget) string {
	if t.IsRepository() {
		return "repository " + t.Repository
	}

	return "org " + t.Org
}

// targetNames lists a config's target names, for a diagnostic.
func targetNames(cfg *config.Config) string {
	names := make([]string, 0, 2)
	for _, t := range cfg.GitHubTargets() {
		names = append(names, t.Name)
	}

	return strings.Join(names, ", ")
}

// targetByName resolves a --target flag against the config.
//
// AN EMPTY NAME MEANS THE ONLY TARGET, which is every deployment written before
// targets existed; with several declared, a command that acts on one has to be
// told which, because guessing between credentials is the mistake the flag
// exists to make impossible.
func TargetByName(cfg *config.Config, name string) (config.GitHubTarget, error) {
	targets := cfg.GitHubTargets()
	if len(targets) == 0 {
		return config.GitHubTarget{}, errors.New("the config has no github section and no " +
			"targets list, so it names no organization or repository")
	}

	if name == "" {
		if len(targets) == 1 {
			return targets[0], nil
		}

		return config.GitHubTarget{}, fmt.Errorf("this deployment serves %d targets (%s); name "+
			"one with --target", len(targets), targetNames(cfg))
	}

	target, ok := cfg.GitHubTarget(name)
	if !ok {
		return config.GitHubTarget{}, fmt.Errorf("target %q is not one the config declares (%s)",
			name, targetNames(cfg))
	}

	return target, nil
}

// scaleSetGitHubURL is the web host targets live on, empty for github.com. A
// var beside githubAPIBase for the same reason: a test points both at a fake
// Actions service, and production never sets either.
var ScaleSetGitHubURL = ""

// newScaleSetClientFor builds the GitHub client for one target, reading the
// key with the same hardened reader `billet check` uses.
//
// Shared so teardown and the server authenticate identically. A second,
// slightly-different construction is how one of them ends up talking to a
// different owner than the other.
func NewScaleSetClientFor(ctx context.Context, cfg *config.Config, target config.GitHubTarget) (*scaleset.Client, error) {
	if cfg.Server.TokenBroker != nil {
		broker, err := NewBrokerClient(cfg)
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", target.Name, err)
		}

		client, err := scaleset.New(scaleset.Config{
			Target:         GitHubTargetOf(target),
			GitHubURL:      ScaleSetGitHubURL,
			APIURL:         GitHubAPIBase,
			InstallationID: target.InstallationID,
			Tokens:         TargetTokens(broker, target),
			AppID:          target.AppID,
		}, slog.Default())
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", target.Name, err)
		}

		return client, nil
	}

	key, err := ResolveAppKey(ctx, cfg, target)
	if err != nil {
		return nil, err
	}

	// A REPOSITORY TARGET'S TOKENS ARE BILLET'S OWN, NARROWED TO ITS REPOSITORY.
	// The vendored client mints for the whole installation, and one App may be
	// installed on several of its owner's repositories, other targets' among them;
	// so it is handed a source, as a broker's deployment is, and never the key.
	if target.IsRepository() {
		client, err := scaleset.New(scaleset.Config{
			Target:         GitHubTargetOf(target),
			GitHubURL:      ScaleSetGitHubURL,
			APIURL:         GitHubAPIBase,
			InstallationID: target.InstallationID,
			Tokens: github.NewAppKeyTokens(GitHubAPIBase, target.AppID, target.InstallationID, key,
				KeyTokenScope(cfg, target)),
			AppID: target.AppID,
		}, slog.Default())
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", target.Name, err)
		}

		return client, nil
	}

	appIdentity := target.ClientID
	if appIdentity == "" {
		appIdentity = strconv.FormatInt(target.AppID, 10)
	}

	client, err := scaleset.New(scaleset.Config{
		Target:         GitHubTargetOf(target),
		GitHubURL:      ScaleSetGitHubURL,
		APIURL:         GitHubAPIBase,
		ClientID:       appIdentity,
		InstallationID: target.InstallationID,
		PrivateKey:     string(key),
		AppID:          target.AppID,
	}, slog.Default())
	if err != nil {
		return nil, fmt.Errorf("target %s: %w", target.Name, err)
	}

	return client, nil
}

// newScaleSetClients builds one client per target, in config order.
//
// ALL OF THEM BEFORE ANY IS USED: a control plane that could reach one owner's
// App and not another's must not start serving the one, because the tiers on
// the other would advertise nothing with nothing saying why.
func NewScaleSetClients(ctx context.Context, cfg *config.Config) ([]Target, error) {
	targets := cfg.GitHubTargets()
	if len(targets) == 0 {
		return nil, errors.New("no github section or targets list in the config")
	}

	out := make([]Target, 0, len(targets))

	for _, target := range targets {
		client, err := NewScaleSetClientFor(ctx, cfg, target)
		if err != nil {
			return nil, err
		}

		out = append(out, Target{Config: target, Client: client})
	}

	return out, nil
}

// appKeyFilePaths is every target's key path, for the lifecycle commands that
// inspect, contain and preserve the files a deployment is made of. Empty under
// the store backend, where no target names a file.
//
// A broker's client key is among them: this host's service reads it, and a lifecycle
// command has to hand it over and leave it standing as it does an App key.
func KeyFilePaths(cfg *config.Config) []string {
	var paths []string

	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		paths = append(paths, cfg.Server.TokenBroker.ClientKeyPath)
	}

	// ONE PATH PER APP: a target sharing another's App names its holder's key.
	for _, target := range cfg.GitHubTargets() {
		if target.PrivateKeyPath != "" && target.HoldsOwnApp() {
			paths = append(paths, target.PrivateKeyPath)
		}

		// A WORKSPACES APP'S KEY IS READ BY THE SAME SERVICE (#512), so it is handed
		// over and kept standing as the App key is; one that is absent is skipped by
		// the hand-over and refuses workspaces alone.
		if w := target.WorkspacesApp; w != nil && w.PrivateKeyPath != "" {
			paths = append(paths, w.PrivateKeyPath)
		}
	}

	return paths
}

// WorkspacesKeyFilePaths is every target's workspaces App key path (#512): among
// KeyFilePaths for the lifecycle's hand-over, and apart from them for what reads a
// key at startup, because a workspaces key is read per proof and its absence (a
// restored host's state, #991) refuses workspaces and nothing else.
func WorkspacesKeyFilePaths(cfg *config.Config) []string {
	var paths []string

	for _, target := range cfg.GitHubTargets() {
		if w := target.WorkspacesApp; w != nil && w.PrivateKeyPath != "" {
			paths = append(paths, w.PrivateKeyPath)
		}
	}

	return paths
}

// githubAPIBase is the API base cmdCheck verifies the App against — a var
// rather than the constant so tests can point it at a fake instead of the real
// GitHub, which a unit test must never reach. Empty selects the default.
var GitHubAPIBase = ""
