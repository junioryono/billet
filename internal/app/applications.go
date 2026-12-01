package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// ResolveServedOwner names an application's owner (#1025): one of the accounts
// the deployment serves, by GitHub's id for it, read through an installation that
// serves it. A login no target serves is refused, naming those it does.
//
// Every target serving the login is asked, so which comes first in the
// configuration never decides: an installation suspended or reaching no
// repository is passed over, and the account is the one any other proved. An
// answer that contradicts the login (another account at it than the installation
// serves, or no account at it at all) refuses, wherever it comes, since no other
// installation's proof could make the login that account.
func ResolveServedOwner(ctx context.Context, cfg *config.Config, login string) (github.Account, error) {
	targets := cfg.GitHubTargets()

	var matching []config.GitHubTarget
	served := make([]string, 0, len(targets))
	for _, t := range targets {
		owner := t.Owner()
		served = append(served, owner)
		if strings.EqualFold(owner, login) {
			matching = append(matching, t)
		}
	}
	if len(matching) == 0 {
		slices.Sort(served)

		return github.Account{}, fmt.Errorf("%s is not an account this deployment serves; an application belongs "+
			"to one of %s", strconv.Quote(login), strings.Join(slices.Compact(served), ", "))
	}

	var (
		proved *github.Account
		failed []error
	)
	for _, target := range matching {
		tokens, err := targetTokenSource(ctx, cfg, target)
		if err != nil {
			failed = append(failed, fmt.Errorf("target %s: %w", target.Name, err))

			continue
		}
		account, err := github.ReadAccount(ctx, GitHubAPIBase, tokens, target.Owner())
		switch {
		case err == nil:
			if proved != nil && proved.ID != account.ID {
				return github.Account{}, fmt.Errorf("targets serving %s prove accounts %d and %d; the "+
					"configuration's owners need checking", strconv.Quote(login), proved.ID, account.ID)
			}
			if proved == nil {
				proved = &account
			}
		case errors.Is(err, github.ErrNotInstallationAccount), errors.Is(err, github.ErrNoAccount):
			// GITHUB'S OWN WORD AGAINST THE LOGIN, another account at it or none, is
			// never outvoted by another target's proof: the login moved between reads.
			return github.Account{}, fmt.Errorf("target %s: %w", target.Name, err)
		default:
			failed = append(failed, fmt.Errorf("target %s: %w", target.Name, err))
		}
	}
	if proved != nil {
		return *proved, nil
	}

	return github.Account{}, errors.Join(failed...)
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
