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
// installation's proof could make the login that account; so do two different
// accounts GitHub named at the login, even where one installation could not prove
// its own (#1115).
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
		// observed is every account GitHub named at the login, proved or not: two
		// are the login moving between reads, whichever installation proved one.
		observed []int64
	)
	for _, target := range matching {
		cred, err := TargetCredentialOf(ctx, cfg, target)
		if err != nil {
			failed = append(failed, err)

			continue
		}
		account, err := github.ReadAccount(ctx, GitHubAPIBase, cred.Tokens, target.Owner())
		unproved, isUnproved := errors.AsType[*github.UnprovedAccount](err)
		switch {
		case err == nil:
			observed = append(observed, account.ID)
			if proved == nil {
				proved = &account
			}
		case errors.Is(err, github.ErrNotInstallationAccount), errors.Is(err, github.ErrNoAccount):
			// GITHUB'S OWN WORD AGAINST THE LOGIN, another account at it or none, is
			// never outvoted by another target's proof: the login moved between reads.
			return github.Account{}, fmt.Errorf("target %s: %w", target.Name, err)
		case isUnproved:
			observed = append(observed, unproved.ID)
			failed = append(failed, fmt.Errorf("target %s: %w", target.Name, err))
		default:
			failed = append(failed, fmt.Errorf("target %s: %w", target.Name, err))
		}
	}
	for _, id := range observed {
		if id != observed[0] {
			return github.Account{}, fmt.Errorf("GitHub named accounts %d and %d at %s through the targets "+
				"serving it; the login may have been renamed and taken between the reads, so the configuration's "+
				"owners need checking", observed[0], id, strconv.Quote(login))
		}
	}
	if proved != nil {
		return *proved, nil
	}

	return github.Account{}, errors.Join(failed...)
}
