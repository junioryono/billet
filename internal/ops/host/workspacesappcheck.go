package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// checkWorkspacesApp proves a target's workspaces App the way its runner App is
// proved (#512), and answers a verdict `billet check` fails on, or nil.
//
// A VERDICT IS FATAL: an App holding more than a workspace needs falsifies the
// credential-isolation claim whether or not a workspace ever runs, and one holding
// less refuses every workspace token. COULD-NOT-TELL IS ADVISORY, as the runner
// App's is. AND AN ABSENT KEY IS SAID, NOT FAILED: nothing reads it until a
// workspace is created, so its absence (a restored host, whose archive does not
// carry it, #991) refuses workspaces and nothing else, and the runners must not
// stop for it.
func checkWorkspacesApp(ctx context.Context, env cli.Env, cfg *config.Config, target config.GitHubTarget,
	skipNetwork bool,
) error {
	w := target.WorkspacesApp
	if w == nil {
		return nil
	}

	fmt.Fprintf(env.Stdout, "workspaces app %d, installation %d, key %s\n", w.AppID, w.InstallationID,
		w.PrivateKeyPath)

	key, err := app.ResolveWorkspacesAppKey(cfg, target)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		fmt.Fprintf(env.Stdout, "workspaces  key missing at %s: workspaces are refused until it is replaced "+
			"(generate a new key on the App's settings page; backups do not carry it yet, %s)\n",
			w.PrivateKeyPath, config.WorkspacesAppKeyFollowUp)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "workspaces  FAILED: %v\n", err)

		return fmt.Errorf("target %s's workspaces App key: %w", target.Name, err)
	case skipNetwork:
		fmt.Fprintf(env.Stdout, "workspaces  (verification skipped during maintenance)\n")

		return nil
	}

	inst, err := github.VerifyWorkspacesAppAt(ctx, nil, app.GitHubAPIBase, w.AppID, key, app.GitHubTargetOf(target),
		w.InstallationID)

	switch {
	case errors.Is(err, github.ErrAppUnverifiable):
		fmt.Fprintf(env.Stdout, "workspaces  UNVERIFIED: %v\n", err)

		return nil
	case err != nil:
		fmt.Fprintf(env.Stdout, "workspaces  FAILED: %v\n", err)

		return fmt.Errorf("target %s's workspaces App: %w", target.Name, err)
	}

	fmt.Fprintf(env.Stdout, "workspaces  verified: installation %d on %s, exactly contents and pull requests "+
		"write with metadata read\n", inst.ID, target.Path())

	return nil
}
