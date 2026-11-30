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
	// AN UNREADABLE SET OF TARGETS DECIDES NOTHING. Read as none, it would send the
	// run on to create an App, which spends a key GitHub issues once.
	var blocks []targetBlock

	if plan.path != "" {
		read, err := readTargetBlocks(plan.body)
		if err != nil {
			return "", fmt.Errorf("%s: read its targets to decide whether an App it holds serves %s: %w",
				plan.path, identity.Repository, err)
		}

		blocks = read
	}

	holder, err := chooseHolder(plan, identity, blocks, named, newApp)
	if err != nil {
		return "", err
	}

	// A REPOSITORY ANOTHER TARGET ALREADY SERVES gains a tier, not a second target,
	// wherever either entry would share an App: config refuses that pair, so it is
	// refused here, before a key is reserved or GitHub is asked, on the path that
	// creates an App as on the one that shares one. Two entries each holding an App
	// of their own still load, as before `app:` existed.
	if other, sharing := servedBy(blocks, identity); other != "" && (holder != "" || sharing) {
		return "", fmt.Errorf("%s is already served by target %s; give that target another tier rather than "+
			"the repository a second target", identity.Repository, other)
	}

	switch {
	// AN APP OTHER TARGETS SHARE IS NOT REPLACED HERE: they would resolve to the new
	// App, which is installed on none of their repositories, and every one of them
	// would fail its first registration.
	case holder == "":
		if sharers := sharersOf(blocks, identity.targetName()); len(sharers) > 0 {
			return "", fmt.Errorf("target %s's App also serves %s (app: %s), and a new App for %s would be "+
				"installed on none of their repositories. Move them first: remove their `app:` and give each an "+
				"App, or share another, then run this again", identity.targetName(), strings.Join(sharers, ", "),
				identity.targetName(), identity.targetName())
		}

	// A TARGET ALREADY SHARING ONE APP IS NOT MOVED ONTO ANOTHER: the installation
	// it leaves was verified for its needs and the one it joins was not.
	case plan.hasApp && plan.existing.App != "" && plan.existing.App != holder:
		return "", fmt.Errorf("target %s already shares target %s's App; remove its `app:` and run this "+
			"again to move it to target %s's", identity.targetName(), plan.existing.App, holder)
	}

	return holder, nil
}

// chooseHolder is decideShare's choice between sharing a candidate's App and
// creating one, before the checks that hold either way.
func chooseHolder(plan configEdit, identity GitHubBlock, blocks []targetBlock, named string, newApp bool,
) (string, error) {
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

	candidates := shareCandidates(blocks, identity)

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

// targetBlock is one target's identity as a config not yet valid writes it.
type targetBlock struct {
	name string
	doc  identityDoc
}

// readTargetBlocks reads the github block and every targets entry leniently, in
// config order. A config that does not decode is an error, never no targets.
func readTargetBlocks(raw []byte) ([]targetBlock, error) {
	var doc struct {
		GitHub  identityDoc `yaml:"github"`
		Targets []struct {
			Name        string `yaml:"name"`
			identityDoc `yaml:",inline"`
		} `yaml:"targets"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}

	blocks := []targetBlock{{config.DefaultTargetName, doc.GitHub}}
	for _, entry := range doc.Targets {
		blocks = append(blocks, targetBlock{entry.Name, entry.identityDoc})
	}

	return blocks, nil
}

// servedBy names another target that already serves the block's repository, or "",
// and whether that target shares an App.
func servedBy(blocks []targetBlock, identity GitHubBlock) (string, bool) {
	for _, block := range blocks {
		if block.name != identity.targetName() && block.doc.Repository != "" &&
			strings.EqualFold(block.doc.Repository, identity.Repository) {
			return block.name, block.doc.App != ""
		}
	}

	return "", false
}

// sharersOf names every target whose `app` is the named one.
func sharersOf(blocks []targetBlock, holder string) []string {
	var out []string

	for _, block := range blocks {
		if block.doc.App == holder && block.name != holder {
			out = append(out, block.name)
		}
	}

	return out
}

// shareCandidates is every target holding an App of its own for a repository of
// the new one's owner, other than the target being written, in config order.
func shareCandidates(blocks []targetBlock, identity GitHubBlock) []string {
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

	// THE WHOLE EDIT, RENDERED AND LOADED BEFORE ANYTHING IS ASKED OF GITHUB, so a
	// config this run would leave unloadable is refused while it is untouched.
	rendered, proposed, err := renderShare(plan, shared, cfg)
	if err != nil {
		return err
	}

	key, err := app.ResolveAppKey(ctx, cfg, holder)
	if err != nil {
		return err
	}

	// THE INSTALLATION IS ONE GRANT, so it is held to what every target it will
	// serve needs, as `billet check` holds it: the new one's included, which is
	// why this asks the config as it will be.
	actions := app.InstallationActionsAccessOf(proposed, holderName)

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

	if err := ReplaceConfig(env, plan.path, plan.body, rendered); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Done. %s is in installation %d.\n\n", identity.Repository, inst.ID)
	fmt.Fprintf(env.Stdout, "  config           %s (targets[%s] names app: %s)\n", plan.path,
		identity.targetName(), holderName)
	fmt.Fprintf(env.Stdout, "\nThen run: billet check --config %s\n", plan.path)

	return nil
}

// renderShare is the config as the share leaves it, and that config loaded.
//
// A TIER THAT NAMED NO TARGET BELONGED TO THE ONLY ONE, and the second target this
// adds would leave it naming none of two, which config refuses; so each such tier
// is written with the target it already had, which is what a load made of it.
func renderShare(plan configEdit, shared GitHubBlock, cfg *config.Config) ([]byte, *config.Config, error) {
	rendered, err := renderIdentity(plan.body, shared)
	if err != nil {
		return nil, nil, fmt.Errorf("%s cannot take the targets entry: %w", plan.path, err)
	}

	if targets := cfg.GitHubTargets(); len(targets) == 1 {
		rendered, err = pinTiersTo(rendered, targets[0].Name)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: name its tiers' target: %w", plan.path, err)
		}
	}

	proposed, err := config.Parse(plan.path, rendered)
	if err != nil {
		return nil, nil, fmt.Errorf("%s would not load with targets[%s] added, so it was not changed: %w",
			plan.path, shared.targetName(), err)
	}

	return rendered, proposed, nil
}

// pinTiersTo writes `target: name` on every tier that names neither a target nor
// a set of them.
func pinTiersTo(raw []byte, name string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the config is not a mapping")
	}

	root := doc.Content[0]

	for i := 0; i+1 < len(root.Content); i += 2 {
		if !IsKey(root.Content[i], "tiers") || root.Content[i+1].Kind != yaml.SequenceNode {
			continue
		}

		for _, tier := range root.Content[i+1].Content {
			if tier.Kind != yaml.MappingNode {
				continue
			}

			// DECODED, NOT SCANNED FOR KEYS: a merged anchor can carry either key, and
			// an empty `target` names nothing, as a load reads it.
			var named struct {
				Target  string `yaml:"target"`
				Targets any    `yaml:"targets"`
			}
			if err := tier.Decode(&named); err != nil {
				return nil, fmt.Errorf("read a tier's target: %w", err)
			}

			// A FRESH SCALAR, NEVER THE OLD VALUE EDITED: an empty target written as
			// an alias would keep its kind, and be emitted as an alias named for the
			// target, which can resolve to another anchor altogether.
			if named.Target == "" && named.Targets == nil {
				// AN ANCHORED TARGET IS NOT REWRITTEN: other values may alias it, and
				// replacing it would leave them aliasing nothing, while editing it
				// would change them too. Refused while the config is untouched.
				for j := 0; j+1 < len(tier.Content); j += 2 {
					if IsKey(tier.Content[j], "target") && tier.Content[j+1].Anchor != "" {
						return nil, fmt.Errorf("a tier's empty target carries the anchor &%s, which other values "+
							"may alias; write `target: %s` on that tier yourself and run this again",
							tier.Content[j+1].Anchor, name)
					}
				}

				RemoveScalar(tier, "target")
				SetScalar(tier, "target", name)
			}
		}
	}

	return encodeConfig(&doc)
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
		if err := openBrowser(ctx, page); err != nil {
			fmt.Fprintf(env.Stdout, "(no browser opened: %v; open the page above yourself)\n", err)
		}
	}

	fmt.Fprintf(env.Stdout, "Waiting for GitHub to report it (Ctrl-C stops; nothing has been changed)...\n")

	waitCtx, cancel := context.WithTimeout(ctx, github.ManifestTTL)
	defer cancel()

	return github.WaitForInstallationAt(waitCtx, nil, app.GitHubAPIBase, holder.AppID, key, target,
		shareInstallPoll)
}
