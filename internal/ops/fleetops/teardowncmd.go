package fleetops

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/app"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/scaleset"
)

// cmdTeardown removes the scale sets billet created.
//
// It exists because there is no other way to remove them. A scale set created
// through the API has no delete control in GitHub's UI — the org's runner list
// shows it with no options menu, and its detail page offers statistics and
// nothing else. Without this command, billet creates objects on somebody's
// organization that they cannot clean up by hand.
//
// Deliberately NOT part of any automatic path. Nothing about stopping the server
// should delete a scale set: an operator restarting billet, or running it on a
// second host, would find their tiers dismantled underneath them. Teardown is a
// thing an operator asks for, once, on purpose.
func Teardown(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet teardown", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	tier := fs.String("tier", "", "delete the scale set with this name (a tier's runs_on, which defaults to its label)")
	all := fs.Bool("all", false, "delete every tier's scale set")
	force := fs.Bool("force", false,
		"delete even if the scale set's labels are not this tier's (requires --tier)")
	group := fs.String("runner-group", "",
		"the runner group to look in, for a --tier the config no longer declares")
	targetName := fs.String("target", "",
		"the one target to act on for --tier (default: every target declaring it, or the only one)")
	yes := fs.Bool("yes", false, "skip the confirmation prompt")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// Checked HERE rather than inside the client. config.Load accepts a node-only
	// config with no github section, and everything below resolves a target — so
	// without this a node config fails obscurely instead of explaining itself.
	if len(cfg.GitHubTargets()) == 0 {
		return fmt.Errorf("%s has no github section and no targets, so it names no "+
			"organization or repository to delete anything from", *cfgPath)
	}

	// "Delete everything" is NEVER the default for a destructive command. An omitted
	// --tier is indistinguishable from `--tier "$TIER"` with TIER unset, so a script
	// with an empty variable would delete every scale set in the org while looking
	// like it asked for one.
	switch {
	case *all && *tier != "":
		return errors.New("pass either --tier or --all, not both")
	case *all && *force:
		return errors.New("--force applies to one scale set at a time, so it needs --tier")
	case !*all && *tier == "":
		return errors.New("name a tier with --tier, or pass --all to delete every tier's " +
			"scale set")
	}

	if *all && *targetName != "" {
		return errors.New("--target scopes one --tier; --all walks every target")
	}

	// --target SCOPES THE NAME TO ONE TARGET. Several targets may declare one
	// scale-set name, and one may have stopped declaring it while another still
	// does; unscoped, the name matches the live set and the leftover stays.
	candidates := cfg.Tiers
	if *targetName != "" {
		if candidates, err = TiersOnTarget(cfg, *targetName); err != nil {
			return err
		}
	}

	wanted, undeclared, err := teardownTargets(candidates, *tier, *group, *force)
	if err != nil {
		return err
	}

	// SAID OUT LOUD, because this is the one path that acts on something the
	// config does not describe. The operator is deleting by name in a group they
	// named, and nothing was cross-checked against a tier definition.
	if undeclared {
		if declaredIn, ok := declaredGroup(candidates, *tier); ok {
			fmt.Fprintf(env.Stdout, "%q is declared in runner group %q in %s, and that scale set is left alone. "+
				"Deleting the one of that name in runner group %q, which no tier declares.\n\n",
				*tier, declaredIn, *cfgPath, groupOrDefault(*group))
		} else {
			fmt.Fprintf(env.Stdout, "%q is not a tier in %s. Deleting it by name from runner group %q.\n\n",
				*tier, *cfgPath, groupOrDefault(*group))
		}
	}

	// EVERY TARGET IN CONFIG ORDER, each with its own client and its own
	// confirmation: a scale set lives on exactly one owner, and the credential
	// that deletes it is that owner's App.
	for _, target := range cfg.GitHubTargets() {
		mine := make([]config.Tier, 0, len(wanted))

		for i := range wanted {
			t := &wanted[i]

			switch {
			case undeclared:
				// An undeclared tier names its target with --target, or has the
				// only target there is.
				resolved, err := app.TargetByName(cfg, *targetName)
				if err != nil {
					return err
				}

				if resolved.Name == target.Name {
					mine = append(mine, *t)
				}
			default:
				resolved, ok := cfg.TierTarget(t)
				if ok && resolved.Name == target.Name {
					mine = append(mine, *t)
				}
			}
		}

		if len(mine) == 0 {
			continue
		}

		if err := teardownOnTarget(ctx, env, cfg, target, mine, *force, *yes); err != nil {
			return err
		}
	}

	fmt.Fprintln(env.Stdout, "Done.")

	return nil
}

// teardownOnTarget removes the wanted scale sets from one target.
func teardownOnTarget(
	ctx context.Context, env cli.Env, cfg *config.Config, target config.GitHubTarget,
	wanted []config.Tier, force, yes bool,
) error {
	client, err := app.NewScaleSetClientFor(ctx, cfg, target)
	if err != nil {
		return err
	}

	path := target.Path()

	// The ACTUAL objects, fetched before anything is destroyed. An operator
	// confirming a destructive act should be shown what is on GitHub, not the
	// names they typed into their own config.
	fmt.Fprintf(env.Stdout, "This deletes the following from %s (target %s):\n\n", app.DescribeGitHubTarget(target), target.Name)

	present := make([]config.Tier, 0, len(wanted))
	// ids are GitHub's ids for the sets present, which their kept assignments are keyed by.
	ids := make([]int, 0, len(wanted))

	for i := range wanted {
		t := &wanted[i]

		set, labels, err := client.Describe(ctx, t.ScaleSetName(), t.RunnerGroup)
		if err != nil {
			return err
		}

		if set == nil {
			fmt.Fprintf(env.Stdout, "  %-32s not present\n", t.ScaleSetName())

			if err := forgetScaleSet(ctx, cfg, path, groupOrDefault(t.RunnerGroup), t.ScaleSetName()); err != nil {
				fmt.Fprintf(env.Stdout, "  %-32s billet could not forget it (%v); the control plane "+
					"will keep reporting it\n", t.ScaleSetName(), err)
			}

			continue
		}

		present = append(present, *t)
		ids = append(ids, set.ID)

		fmt.Fprintf(env.Stdout, "  %-32s id %d, group %s, labels %v\n", t.ScaleSetName(), set.ID, set.Group, labels)
	}

	if len(present) == 0 {
		fmt.Fprintln(env.Stdout, "\nNothing to do here.")

		return nil
	}

	fmt.Fprintln(env.Stdout, "\nRunners already registered to them are removed by GitHub.")

	if !yes {
		if err := confirmTarget(ctx, env, path); err != nil {
			return err
		}
	}

	for i := range present {
		t := &present[i]

		// THE SET THAT WAS SHOWN, by its id, and nothing that took its name since: what is
		// deleted is what was confirmed, and its id is what its kept assignments are
		// forgotten by (Codex review, 2026-12-02).
		deleted, err := client.DeleteDescribedScaleSet(ctx, t.ScaleSetName(), t.RunnerGroup,
			[]string{t.ScaleSetName()}, force, ids[i])
		if err != nil {
			return err
		}

		// Reported distinctly. Absence is scoped to the runner group being asked
		// about, so a tier created under a different group reports "not present"
		// here while the original survives — and an operator who reads that as
		// "deleted" walks away from an object that is still there.
		if !deleted {
			fmt.Fprintf(env.Stdout, "%s: nothing in runner group %q; if it was created under a different "+
				"group it is still there\n", t.ScaleSetName(), groupOrDefault(t.RunnerGroup))

			continue
		}

		if err := forgetScaleSet(ctx, cfg, path, groupOrDefault(t.RunnerGroup), t.ScaleSetName()); err != nil {
			fmt.Fprintf(env.Stdout, "%s: deleted, but billet could not forget it had created it (%v); "+
				"the control plane will keep reporting it until this is cleared\n", t.ScaleSetName(), err)
		}

		// THE ASSIGNMENTS KEPT FOR THE SET GITHUB DELETED, by the id it was described
		// under, and only on GitHub's acknowledged deletion: kept assignments are keyed by
		// their scale set's id, so no name, runner group or tier can stand for another
		// set's (Codex review, 2026-12-02).
		forgetKeptFor(ctx, env, cfg, path, ids[i], t.ScaleSetName())
	}

	return nil
}

// forgetKeptFor forgets the kept assignments of a scale set GitHub acknowledged
// deleting (#950). A row left by a forget that failed is never read again, since a set
// made again has another id.
func forgetKeptFor(ctx context.Context, env cli.Env, cfg *config.Config, path string, id int, name string) {
	ended, err := forgetKeptAssignments(ctx, cfg, path, id)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "%s: deleted, but billet could not forget the assignments it kept for it "+
			"(%v); nothing reads them again, since a scale set made again has another id\n", name, err)
	case ended > 0:
		fmt.Fprintf(env.Stdout, "%s: forgot %d assignment(s) it kept, which GitHub assigns again elsewhere at "+
			"their deadline\n", name, ended)
	}
}

// groupOrDefault names the runner group a tier resolves to, for messages.
func groupOrDefault(group string) string {
	if group == "" {
		return scaleset.DefaultRunnerGroup
	}

	return group
}

// confirmTarget makes the operator type the target's GitHub path.
//
// Typed confirmation rather than y/N: this is destructive against somebody's
// organization or repository, and the cost of a stray keystroke is a tier that
// silently stops accepting work.
//
// Read on a goroutine so the context still wins. fmt.Scanln does not observe
// cancellation, so a Ctrl-C at the prompt would otherwise cancel ctx and leave
// the process blocked on stdin.
func confirmTarget(ctx context.Context, env cli.Env, path string) error {
	fmt.Fprintf(env.Stdout, "\nType the target (%s) to confirm: ", path)

	typed := make(chan string, 1)
	failed := make(chan error, 1)

	go func() {
		var answer string

		if _, err := fmt.Scanln(&answer); err != nil {
			failed <- err

			return
		}

		typed <- answer
	}()

	select {
	case <-ctx.Done():
		fmt.Fprintln(env.Stdout)

		return ctx.Err()
	case err := <-failed:
		return fmt.Errorf("teardown cancelled: %w", err)
	case answer := <-typed:
		if answer != path {
			return errors.New("teardown cancelled")
		}

		return nil
	}
}
