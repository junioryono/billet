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
// cache publication and an alert rule naming a branch or a step need. A rule is
// not scoped to a target, so one that reads GitHub's records asks it of every
// target.
func ActionsAccessOf(cfg *config.Config, name string) github.ActionsAccess {
	switch {
	case cfg.TargetNeedsActionsWrite(name):
		return github.ActionsWrite
	case cfg.TargetNeedsRunEvidence(name), cfg.AlertsNeedRunRecords():
		return github.ActionsRead
	default:
		return github.ActionsNone
	}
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

	for _, target := range cfg.GitHubTargets() {
		if target.PrivateKeyPath != "" {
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
