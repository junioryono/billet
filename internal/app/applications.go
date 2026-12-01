package app

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// ResolveServedOwner names an application's owner (#1025): one of the accounts
// the deployment serves, by GitHub's id for it, read through the installation
// that serves it. A login no target serves is refused, naming those it does.
func ResolveServedOwner(ctx context.Context, cfg *config.Config, login string) (github.Account, error) {
	targets := cfg.GitHubTargets()

	var (
		target config.GitHubTarget
		found  bool
	)
	served := make([]string, 0, len(targets))
	for _, t := range targets {
		owner := t.Owner()
		served = append(served, owner)
		if !found && strings.EqualFold(owner, login) {
			target, found = t, true
		}
	}
	if !found {
		slices.Sort(served)

		return github.Account{}, fmt.Errorf("%s is not an account this deployment serves; an application belongs "+
			"to one of %s", strconv.Quote(login), strings.Join(slices.Compact(served), ", "))
	}

	tokens, err := targetTokenSource(ctx, cfg, target)
	if err != nil {
		return github.Account{}, fmt.Errorf("target %s: %w", target.Name, err)
	}

	return github.ReadAccount(ctx, GitHubAPIBase, tokens, target.Owner())
}

// targetTokenSource is where one target's installation tokens come from: the
// deployment's broker, or the target's App key.
func targetTokenSource(ctx context.Context, cfg *config.Config, target config.GitHubTarget,
) (github.TokenSource, error) {
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		broker, err := NewBrokerClient(cfg)
		if err != nil {
			return nil, err
		}

		return TargetTokens(broker, target), nil
	}

	key, err := ResolveAppKey(ctx, cfg, target)
	if err != nil {
		return nil, err
	}

	return github.NewAppKeyTokens(GitHubAPIBase, target.AppID, target.InstallationID, key,
		KeyTokenScope(cfg, target)), nil
}
