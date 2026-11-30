package setup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// shareInstallPoll is how often the share path asks whether the repository has
// joined the App's installation. A var so a test does not wait.
var shareInstallPoll = 3 * time.Second

// decideShare names the target whose App this run shares, or "" to create one.
//
// A FURTHER REPOSITORY OF AN OWNER THE CONFIG ALREADY HOLDS AN APP FOR IS SERVED BY
// THAT APP unless --new-app says otherwise: one App installed on several of an
// owner's repositories is one key and one installation where an App each was
// several, and every token billet mints from it reaches one repository. When the
// config holds several such Apps, --app names one; guessing between credentials
// is the mistake the flag exists to make impossible.
func decideShare(plan configEdit, identity GitHubBlock, named string, newApp bool) (string, error) {
	if newApp {
		return "", nil
	}

	if named != "" {
		switch {
		case identity.Repository == "":
			return "", errors.New("--app serves a further REPOSITORY with an App the config holds; an " +
				"organization target holds an App of its own")
		case plan.path == "":
			return "", errors.New("--app shares an App the config records, and no --config was given to read it from")
		case identity.isDefault():
			return "", fmt.Errorf("--app writes a targets entry, and --target is %s, the github block, which "+
				"always holds its own App; name the further target with --target", config.DefaultTargetName)
		}
	}

	if identity.Repository == "" || plan.path == "" || identity.isDefault() {
		return "", nil
	}

	candidates := shareCandidates(plan.body, identity)

	// AN ENTRY THAT ALREADY HOLDS AN APP OF ITS OWN is not quietly moved onto
	// another: its key would stay on disk, named by nothing, while its App stayed
	// installed on GitHub.
	if plan.hasApp && plan.existing.App == "" && (named != "" || len(candidates) > 0) {
		return "", fmt.Errorf("target %s already holds App %d of its own, and sharing another would leave "+
			"that App's key named by nothing. Remove the entry and run this again to share, or pass "+
			"--new-app to replace its App", identity.targetName(), plan.existing.AppID)
	}

	if named != "" {
		if !slices.Contains(candidates, named) {
			return "", fmt.Errorf("--app %s names no target of %s holding an App of its own for a repository of "+
				"%s%s", named, plan.path, identity.owner(), candidateList(candidates))
		}

		return named, nil
	}

	switch len(candidates) {
	case 0:
		return "", nil
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("%s holds %d Apps for repositories of %s%s; name the one to share with --app, "+
			"or create another with --new-app", plan.path, len(candidates), identity.owner(),
			candidateList(candidates))
	}
}

// candidateList renders the targets an operator may name, for a refusal.
func candidateList(names []string) string {
	if len(names) == 0 {
		return ""
	}

	return " (" + strings.Join(names, ", ") + ")"
}

// owner is the account a repository block belongs to.
func (b GitHubBlock) owner() string {
	owner, _, _ := config.SplitRepository(b.Repository)

	return owner
}

// shareCandidates is every target of a config holding an App of its own for a
// repository of the new one's owner, other than the target being written, read
// leniently and in config order.
func shareCandidates(raw []byte, identity GitHubBlock) []string {
	var doc struct {
		GitHub  identityDoc `yaml:"github"`
		Targets []struct {
			Name        string `yaml:"name"`
			identityDoc `yaml:",inline"`
		} `yaml:"targets"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil
	}

	blocks := []struct {
		name string
		doc  identityDoc
	}{{config.DefaultTargetName, doc.GitHub}}

	for _, entry := range doc.Targets {
		blocks = append(blocks, struct {
			name string
			doc  identityDoc
		}{entry.Name, entry.identityDoc})
	}

	var out []string

	for _, block := range blocks {
		owner, _, ok := config.SplitRepository(block.doc.Repository)
		if !ok || block.doc.AppID <= 0 || block.doc.App != "" || block.name == identity.targetName() ||
			!strings.EqualFold(owner, identity.owner()) {
			continue
		}

		out = append(out, block.name)
	}

	return out
}

// refuseNewAppFlags refuses a flag that shapes a NEW App on a run that shares one:
// the shared App's name, key and permissions are what they are, and a flag that
// silently did nothing would be read as having been applied.
func refuseNewAppFlags(fs *flag.FlagSet) error {
	var given []string

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "key-path", "name", "port", "actions-read", "actions-write":
			given = append(given, "--"+f.Name)
		}
	})

	if len(given) == 0 {
		return nil
	}

	return fmt.Errorf("%s shape a new App, and this run shares one the config holds; drop them, or pass "+
		"--new-app to create one", strings.Join(given, ", "))
}

// shareApp adds a repository to the installation of an App the config holds, and
// records it as a targets entry naming that App.
//
// NOTHING IS SPENT, so every step may refuse. The holder's App is proved first,
// which also proves its key and says what kind of account owns it; then GitHub
// is asked whether the repository is in that App's installation, and the
// operator is sent to add it when it is not. GitHub lets only the installing
// account change which repositories an installation reaches, so this is a
// browser step, and the answer is read back over the App's own authenticated API.
func shareApp(ctx context.Context, env cli.Env, plan configEdit, identity GitHubBlock, holderName string,
	noBrowser bool,
) error {
	cfg, err := config.Load(plan.path)
	if err != nil {
		return fmt.Errorf("sharing target %s's App reads its key through %s, which does not load: %w",
			holderName, plan.path, err)
	}

	holder, ok := cfg.GitHubTarget(holderName)
	if !ok || !holder.HoldsOwnApp() {
		return fmt.Errorf("target %s in %s holds no App of its own to share", holderName, plan.path)
	}

	shared := GitHubBlock{Target: identity.Target, Repository: identity.Repository, App: holderName}

	if _, err := renderIdentity(plan.body, shared); err != nil {
		return fmt.Errorf("%s cannot take the targets entry: %w", plan.path, err)
	}

	key, err := app.ResolveAppKey(ctx, cfg, holder)
	if err != nil {
		return err
	}

	// THE INSTALLATION IS ONE GRANT, so it is held to what every target it will
	// serve needs, as `billet check` holds it.
	actions := app.AppActionsAccessOf(cfg, holderName)

	held, err := github.VerifyAppAt(ctx, nil, app.GitHubAPIBase, holder.AppID, key,
		app.GitHubTargetOf(holder), holder.InstallationID, actions)
	if err != nil {
		return fmt.Errorf("target %s's App could not be proved, so %s was not added to it: %w", holderName,
			identity.Repository, err)
	}

	target := shared.target()

	fmt.Fprintf(env.Stdout, "This run edits %s in place, setting targets[%s] and leaving everything else as it "+
		"is.\n", plan.path, identity.targetName())
	fmt.Fprintf(env.Stdout, "Serving %s with target %s's App (app %d, installation %d) rather than creating "+
		"another.\n", identity.Repository, holderName, holder.AppID, holder.InstallationID)
	fmt.Fprintf(env.Stdout, "Its administration: write reaches every repository the installation is on, so adding "+
		"%s widens it to that\nrepository, exactly as an App of its own would hold there. billet mints every "+
		"token for one repository alone.\n\n", identity.Repository)

	inst, err := github.GetInstallationAt(ctx, nil, app.GitHubAPIBase, holder.AppID, key, target)
	if errors.Is(err, github.ErrNotInstalled) {
		inst, err = waitForSharedRepository(ctx, env, holder, key, target, github.OwnerType(held.Account.Type),
			noBrowser)
	}

	if err != nil {
		return fmt.Errorf("asking GitHub whether %s is in installation %d: %w", identity.Repository,
			holder.InstallationID, err)
	}

	switch {
	case inst.ID != holder.InstallationID:
		return fmt.Errorf("GitHub says the App reaches %s through installation %d, and %s records installation "+
			"%d for target %s; one account has one installation of an App, so that record is stale. Run "+
			"`billet check --config %s`", identity.Repository, inst.ID, plan.path, holder.InstallationID,
			holderName, plan.path)
	case inst.SuspendedAt != nil:
		return fmt.Errorf("installation %d is SUSPENDED (since %s): unsuspend it on the owner's installation "+
			"settings page and run this again", inst.ID, inst.SuspendedAt.Format(time.RFC3339))
	}

	if problems := inst.PermissionMismatches(github.ScopeRepository, actions); len(problems) > 0 {
		return fmt.Errorf("installation %d's permissions differ from what billet requested:\n  %s",
			inst.ID, strings.Join(problems, "\n  "))
	}

	rendered, err := renderIdentity(plan.body, shared)
	if err != nil {
		return fmt.Errorf("%s cannot take the targets entry: %w", plan.path, err)
	}

	if err := ReplaceConfig(env, plan.path, plan.body, rendered); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Done. %s is in installation %d.\n\n", identity.Repository, inst.ID)
	fmt.Fprintf(env.Stdout, "  config           %s (targets[%s] names app: %s)\n", plan.path,
		identity.targetName(), holderName)
	fmt.Fprintf(env.Stdout, "\nThen run: billet check --config %s\n", plan.path)

	return nil
}

// waitForSharedRepository sends the operator to the installation's settings page
// and waits for GitHub to report the repository in it, bounded as onboarding is.
func waitForSharedRepository(ctx context.Context, env cli.Env, holder config.GitHubTarget, key []byte,
	target github.Target, ownerType github.OwnerType, noBrowser bool,
) (*github.Installation, error) {
	page := fmt.Sprintf("%s/%d", github.SettingsURL(target.Owner, ownerType), holder.InstallationID)

	fmt.Fprintf(env.Stdout, "%s is not in the App's installation yet. On this page, choose it under "+
		"\"Repository access\" and save:\n  %s\n\n", target.Path(), page)

	if !noBrowser {
		// THE URL IS PRINTED EITHER WAY, and it carries nothing secret, so a
		// browser that did not open costs a copy and paste.
		_ = openBrowser(ctx, page)
	}

	fmt.Fprintf(env.Stdout, "Waiting for GitHub to report it (Ctrl-C stops; nothing has been changed)...\n")

	waitCtx, cancel := context.WithTimeout(ctx, github.ManifestTTL)
	defer cancel()

	return github.WaitForInstallationAt(waitCtx, nil, app.GitHubAPIBase, holder.AppID, key, target,
		shareInstallPoll)
}
