package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultTargetName is the name of the target the `github:` block declares.
//
// A deployment that serves one organization writes `github:` and nothing else;
// that block IS a target, named so every path that resolves a tier to its
// credential has one vocabulary. A `targets:` entry may not take the name,
// because two blocks naming one target is two spellings of one value.
const DefaultTargetName = "default"

// TargetScope is what kind of GitHub owner a target is: an organization, whose
// runners live in runner groups, or a repository, whose runners belong to it
// alone.
//
// There is no user-account scope. GitHub has three runner scopes — repository,
// organization, enterprise — and a personal account as a whole cannot own
// runners; each of its repositories can, so a personal account is served one
// repository target at a time.
type TargetScope string

const (
	ScopeOrganization TargetScope = "organization"
	ScopeRepository   TargetScope = "repository"
)

// GitHubTarget is one GitHub owner the control plane serves, with the App
// credential that serves it.
//
// A VIEW over GitHubConfig rather than the block itself, so every reader sees
// the `github:` block and each `targets:` entry through one shape, named. The
// block is what the operator writes and the identity edit rewrites; this is
// what the server, the commands and the archive resolve a tier's credential
// through.
type GitHubTarget struct {
	// Name is the target's name in config: DefaultTargetName for the `github:`
	// block, or the entry's own name under `targets:`.
	Name string
	// Org is the organization login, for an organization target.
	Org string
	// Repository is owner/name, for a repository target.
	Repository string
	AppID      int64
	ClientID   string
	// InstallationID is the App's installation on the organization or on the
	// repository's owner.
	InstallationID int64
	// PrivateKeyPath is where this target's App key lives, when the deployment
	// keeps keys in files.
	PrivateKeyPath string
	// AppHolder names the target whose App and key these are: Name itself for a
	// target holding its own App, or the target a `targets:` entry's `app` names,
	// whose app_id, client_id, installation_id and key path are copied here.
	// Empty for an `app` that names no target holding an App of its own.
	AppHolder string
	// WorkspacesApp is the target's workspaces App, nil when it has none. A copy, so
	// a reader cannot reach back into the parsed config.
	WorkspacesApp *WorkspacesAppConfig
}

// HoldsOwnApp reports whether this target holds its own App and key, rather than
// sharing another target's.
func (t GitHubTarget) HoldsOwnApp() bool { return t.AppHolder == t.Name }

// Scope reports whether this target is an organization or a repository.
func (t GitHubTarget) Scope() TargetScope {
	if t.Repository != "" {
		return ScopeRepository
	}

	return ScopeOrganization
}

// IsRepository reports whether this target is a repository.
func (t GitHubTarget) IsRepository() bool { return t.Scope() == ScopeRepository }

// Owner is the account the target belongs to: the organization, or the
// repository's owner.
func (t GitHubTarget) Owner() string {
	if t.Repository == "" {
		return t.Org
	}

	owner, _, _ := SplitRepository(t.Repository)

	return owner
}

// RepositoryName is the repository's own name, or empty for an organization.
func (t GitHubTarget) RepositoryName() string {
	if t.Repository == "" {
		return ""
	}

	_, name, _ := SplitRepository(t.Repository)

	return name
}

// Path is the target's GitHub path: `owner` for an organization, `owner/name`
// for a repository.
//
// THE IDENTITY OF A TARGET ON THE WIRE AND IN THE LEDGER. It is what the
// scale-set client's config URL is built from, what a scale set record is keyed
// by and what an archive names, because a target's config NAME is the
// operator's label and may be renamed, while the path names the thing on
// GitHub the scale sets actually belong to.
func (t GitHubTarget) Path() string {
	if t.Repository != "" {
		return t.Repository
	}

	return t.Org
}

// Where names the block this target came from, for diagnostics.
func (t GitHubTarget) Where() string {
	if t.Name == DefaultTargetName {
		return "github"
	}

	return fmt.Sprintf("targets[%s]", t.Name)
}

// KeyName names this target's App key in a store or a per-target file: the
// bare leaf for the default target, so every deployment written before
// targets existed keeps its key where it was, and a suffixed one for the rest.
//
// THE HOLDER'S NAME, NOT THE TARGET'S: a target sharing another's App reads that
// App's one key, so a store holds one parameter per App however many
// repositories it serves.
func (t GitHubTarget) KeyName(base string) string {
	holder := t.AppHolder
	if holder == "" {
		holder = t.Name
	}

	if holder == DefaultTargetName {
		return base
	}

	return base + "-" + holder
}

// targetOf views one block as a target, before any `app` is resolved: a block
// writing one carries no App identity of its own.
func targetOf(name string, g *GitHubConfig) GitHubTarget {
	t := GitHubTarget{Name: name, Org: g.Org, Repository: g.Repository}

	// THE WORKSPACES APP IS THE BLOCK'S OWN, whether or not its runner App is
	// another target's.
	if g.WorkspacesApp != nil {
		copied := *g.WorkspacesApp
		t.WorkspacesApp = &copied
	}

	if g.App != "" {
		return t
	}

	t.AppID = g.AppID
	t.ClientID = g.ClientID
	t.InstallationID = g.InstallationID
	t.PrivateKeyPath = g.PrivateKeyPath
	t.AppHolder = name

	return t
}

// appHolderOf finds the block a sharing entry's `app` names, when that block
// holds an App of its own: never the entry itself and never another sharer, so
// a reference resolves in one step or not at all.
func (c *Config) appHolderOf(app string) (GitHubTarget, bool) {
	if app == DefaultTargetName {
		if c.GitHub == nil || c.GitHub.App != "" {
			return GitHubTarget{}, false
		}

		return targetOf(DefaultTargetName, c.GitHub), true
	}

	for i := range c.Targets {
		if c.Targets[i].Name == app && c.Targets[i].App == "" {
			return targetOf(app, &c.Targets[i]), true
		}
	}

	return GitHubTarget{}, false
}

// GitHubTargets is every target this config serves, the `github:` block first
// as DefaultTargetName and then the `targets:` list in its written order.
//
// EVERY READER OF cfg.GitHub GOES THROUGH HERE. A reader of the block alone
// serves one target and silently ignores the rest, which for a backup is a
// credential never captured and for a check is a target never verified.
//
// A `targets:` entry writing `app` is RESOLVED here, so every reader sees the App
// that serves it: its holder's app_id, client_id, installation_id and key path,
// with AppHolder naming whose they are. A reference that does not resolve leaves
// them zero, which validation refuses and nothing can mint with.
func (c *Config) GitHubTargets() []GitHubTarget {
	out := make([]GitHubTarget, 0, 1+len(c.Targets))

	if c.GitHub != nil {
		out = append(out, targetOf(DefaultTargetName, c.GitHub))
	}

	for i := range c.Targets {
		t := targetOf(c.Targets[i].Name, &c.Targets[i])

		if app := c.Targets[i].App; app != "" {
			if holder, ok := c.appHolderOf(app); ok {
				t.AppID = holder.AppID
				t.ClientID = holder.ClientID
				t.InstallationID = holder.InstallationID
				t.PrivateKeyPath = holder.PrivateKeyPath
				t.AppHolder = holder.Name
			}
		}

		out = append(out, t)
	}

	return out
}

// AppSharers is every target the App serving the named target serves, the holder
// among them, in config order; nil for a target that names no App. One
// installation is one grant, so what it must hold is the most any of them needs.
func (c *Config) AppSharers(name string) []GitHubTarget {
	target, ok := c.GitHubTarget(name)
	if !ok || target.AppHolder == "" {
		return nil
	}

	var out []GitHubTarget

	for _, t := range c.GitHubTargets() {
		if t.AppHolder == target.AppHolder {
			out = append(out, t)
		}
	}

	return out
}

// TargetShare is the most one target's tiers may hold at once, between them.
// A zero dimension is unbounded by the share.
type TargetShare struct {
	VCPU   int
	Memory ByteSize
}

// TargetShares is every target's share by target name; a target that bounds
// neither dimension is absent.
func (c *Config) TargetShares() map[string]TargetShare {
	blocks := map[string]*GitHubConfig{}
	if c.GitHub != nil {
		blocks[DefaultTargetName] = c.GitHub
	}

	for i := range c.Targets {
		blocks[c.Targets[i].Name] = &c.Targets[i]
	}

	out := map[string]TargetShare{}
	for name, g := range blocks {
		if g.MaxVCPU != 0 || g.MaxMemory != 0 {
			out[name] = TargetShare{VCPU: g.MaxVCPU, Memory: g.MaxMemory}
		}
	}

	return out
}

// MaxTargetWeight is the largest weight a target may be given: a thousand to
// one is already one target taking everything its waiting neighbours would not
// notice, so a larger number is more likely a typo than an intent.
const MaxTargetWeight = 1000

// TargetWeights is every target's weight by target name, with a target that
// writes none weighing 1, and empty when no target writes one.
//
// EMPTY MEANS THE ORDER IS OLDEST FIRST, exactly as it was before weights
// existed: a deployment that never mentions a weight changes in no way.
func (c *Config) TargetWeights() map[string]int {
	targets := map[string]int{}
	weighted := false

	if c.GitHub != nil {
		targets[DefaultTargetName] = c.GitHub.Weight
		weighted = c.GitHub.Weight != 0
	}

	for i := range c.Targets {
		targets[c.Targets[i].Name] = c.Targets[i].Weight
		weighted = weighted || c.Targets[i].Weight != 0
	}

	if !weighted {
		return map[string]int{}
	}

	for name, weight := range targets {
		if weight == 0 {
			targets[name] = 1
		}
	}

	return targets
}

// TargetWeightErrors reports a weight billet could not honour. Exported because
// alloc.New re-applies it on a catalogue that never went through Parse.
func TargetWeightErrors(weights map[string]int) []error {
	var errs []error

	names := make([]string, 0, len(weights))
	for name := range weights {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		if w := weights[name]; w < 1 || w > MaxTargetWeight {
			errs = append(errs, fmt.Errorf("target %q: weight %d must be from 1 to %d", name, w, MaxTargetWeight))
		}
	}

	return errs
}

// validateTargetWeights checks every weight, and refuses one under fill.
//
// A WEIGHT UNDER FILL WOULD DECIDE NOTHING: fill admits whatever fits and ranks
// no waiters, so an operator who wrote one would believe a division the control
// plane never makes.
func (c *Config) validateTargetWeights() []error {
	weights := c.TargetWeights()
	errs := TargetWeightErrors(weights)

	if len(weights) > 0 && c.Server.Order() == AdmissionFill {
		errs = append(errs, fmt.Errorf("a target writes a weight and server.admission_order is %q, which "+
			"admits whatever fits and ranks no waiters, so the weight would decide nothing; remove it, or "+
			"use %q", AdmissionFill, AdmissionFair))
	}

	return errs
}

// ShareTarget is the target a tier's share is keyed by: its own, or the
// default target's when it names none, which is what applyDefaults writes.
func ShareTarget(t Tier) string {
	if t.Target == "" {
		return DefaultTargetName
	}

	return t.Target
}

// TargetShareErrors reports a share billet could not honour.
//
// Exported because alloc.New re-applies it on a catalogue that never went
// through Parse. A share below one of its tiers' shapes, or below what its
// tiers' floors hold between them, is a tier that can never run or a floor that
// can never be kept; one above the deployment ceiling bounds nothing and is
// more likely a typo than an intent.
func TargetShareErrors(shares map[string]TargetShare, tiers []Tier, maxVCPU int,
	maxMemory ByteSize,
) []error {
	var errs []error

	names := make([]string, 0, len(shares))
	for name := range shares {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		share := shares[name]

		if share.VCPU < 0 || share.Memory < 0 {
			errs = append(errs, fmt.Errorf("target %q: max_vcpu and max_memory must not be "+
				"negative", name))

			continue
		}

		if maxVCPU > 0 && share.VCPU > maxVCPU {
			errs = append(errs, fmt.Errorf("target %q: max_vcpu %d is above server.max_vcpu %d, "+
				"so it bounds nothing", name, share.VCPU, maxVCPU))
		}

		if maxMemory > 0 && share.Memory > maxMemory {
			errs = append(errs, fmt.Errorf("target %q: max_memory %s is above server.max_memory "+
				"%s, so it bounds nothing", name, share.Memory, maxMemory))
		}

		var floorVCPU int

		var floorMemory ByteSize

		for i := range tiers {
			t := &tiers[i]
			if ShareTarget(*t) != name {
				continue
			}

			if (share.VCPU > 0 && t.VCPU > share.VCPU) || (share.Memory > 0 && t.Memory > share.Memory) {
				errs = append(errs, fmt.Errorf("tier %q requests %d vCPU and %s, more than its "+
					"target %q's share of %d vCPU and %s; its jobs would never be schedulable",
					t.Label, t.VCPU, t.Memory, name, share.VCPU, share.Memory))
			}

			floorVCPU += t.Reserved * t.VCPU
			floorMemory += ByteSize(t.Reserved) * t.Memory
		}

		if (share.VCPU > 0 && floorVCPU > share.VCPU) ||
			(share.Memory > 0 && floorMemory > share.Memory) {
			errs = append(errs, fmt.Errorf("target %q: its tiers' reserved floors hold %d vCPU "+
				"and %s, more than its share of %d vCPU and %s, so a floor could never be kept",
				name, floorVCPU, floorMemory, share.VCPU, share.Memory))
		}
	}

	return errs
}

// GitHubTarget resolves a target by name.
func (c *Config) GitHubTarget(name string) (GitHubTarget, bool) {
	for _, t := range c.GitHubTargets() {
		if t.Name == name {
			return t, true
		}
	}

	return GitHubTarget{}, false
}

// TierTarget resolves the target a tier belongs to.
//
// An empty tier target resolves to the deployment's only target, which is what
// applyDefaults writes down; asked here as well because a Tier reaches
// TierTargetPolicyErrors from alloc.New too, on a catalogue that never went
// through Parse.
func (c *Config) TierTarget(t *Tier) (GitHubTarget, bool) {
	targets := c.GitHubTargets()

	if t.Target == "" {
		if len(targets) == 1 {
			return targets[0], true
		}

		return GitHubTarget{}, false
	}

	return c.GitHubTarget(t.Target)
}

// defaultTierTargets writes the only target's name onto every tier that names
// none, so nothing downstream has to know that "" meant "the one there is".
func (c *Config) defaultTierTargets() {
	targets := c.GitHubTargets()
	if len(targets) != 1 {
		return
	}

	for i := range c.Tiers {
		if c.Tiers[i].Target == "" {
			c.Tiers[i].Target = targets[0].Name
		}
	}
}

// CheckTargetName is the rule a target's name is held to: the tier-label
// grammar, because a tier names its target by it and both end up in the same
// diagnostics, file names and store parameters. Exported so a command can
// refuse a name before an App is created for it.
func CheckTargetName(name string) error {
	if name == "" {
		return errors.New("a target name is required")
	}

	if !labelRe.MatchString(name) {
		return fmt.Errorf("target name %q must match %s", name, labelRe)
	}

	return nil
}

// validateTargets checks the `github:` block and every `targets:` entry.
//
// The server role needs at least one; every target names exactly one of an
// organization or a repository, held to the transport rule for each; names are
// label-shaped and unique. THE GITHUB BLOCK IS THE FIRST TARGET AND ITS NAME IS
// `default`, unconditionally: a `targets:` list with no `github:` block would
// make its first entry the default by position, which the archive, the identity
// store and the host role all key by name, so a reorder or a rename would
// silently move a credential; and a `targets:` entry named `default` would be
// two spellings of the block.
func (c *Config) validateTargets() []error {
	var errs []error

	if c.GitHub == nil && len(c.Targets) == 0 {
		if c.Server != nil {
			return []error{errNoTarget}
		}

		return nil
	}

	if c.GitHub == nil && len(c.Targets) > 0 {
		errs = append(errs, fmt.Errorf("targets is written without a github block: the github "+
			"block is the first target, named %q, and targets holds the further ones; write "+
			"the first target as github", DefaultTargetName))
	}

	if c.GitHub != nil {
		if c.GitHub.Name != "" {
			errs = append(errs, fmt.Errorf("github.name is not a field: the github block is the "+
				"target named %q, and only a targets entry carries a name", DefaultTargetName))
		}

		// THE FIRST TARGET HOLDS ITS OWN APP, so the archive's default key entry and
		// the store's bare parameter always exist, and a further repository shares
		// that App by naming it rather than the other way round.
		if c.GitHub.App != "" {
			errs = append(errs, fmt.Errorf("github.app is written, and the github block always holds "+
				"its own App: write the App's identity here, and `app: %s` on the targets entry of each "+
				"further repository it serves", DefaultTargetName))
		}

		errs = append(errs, c.GitHub.validate("github")...)
	}

	seen := make(map[string]struct{}, len(c.Targets))

	for i := range c.Targets {
		t := &c.Targets[i]

		where := fmt.Sprintf("targets[%d]", i)
		if t.Name != "" {
			where = fmt.Sprintf("targets[%s]", t.Name)
		}

		switch {
		case t.Name == "":
			errs = append(errs, fmt.Errorf("%s: name is required; a tier names its target by it", where))
		case !labelRe.MatchString(t.Name):
			errs = append(errs, fmt.Errorf("%s: name must match %s", where, labelRe))
		case t.Name == DefaultTargetName:
			errs = append(errs, fmt.Errorf("%s: %q is the github block's name, so this entry and "+
				"that block are two spellings of one target; write the first target as github "+
				"and give this one another name", where, DefaultTargetName))
		}

		if _, dup := seen[t.Name]; dup && t.Name != "" {
			errs = append(errs, fmt.Errorf("%s: duplicate target name", where))
		}

		seen[t.Name] = struct{}{}

		errs = append(errs, t.validate(where)...)

		if t.App != "" {
			errs = append(errs, c.validateAppSharing(where, t)...)
		}
	}

	return errs
}

// repositoryServedElsewhere names another target serving g's repository, compared
// without case, or "".
func (c *Config) repositoryServedElsewhere(g *GitHubConfig) string {
	for _, t := range c.GitHubTargets() {
		if t.Name != g.Name && t.Repository != "" && strings.EqualFold(t.Repository, g.Repository) {
			return t.Where()
		}
	}

	return ""
}

// validateAppSharing checks a targets entry that names another target's App.
//
// ONE APP, ONE OWNER'S REPOSITORIES. GitHub installs an App on an account once,
// on whichever of its repositories the installation selects, and a repository
// target's App holds the repository permission set; so the entry and the App's
// holder are both repositories of one owner, compared as GitHub compares logins,
// without case. The App's identity is written once, on its holder: the same
// fields beside `app` would be two spellings of it, and are refused. (Two entries
// that each write one App's identity in full still load, as they did before
// `app` existed; they are two Apps to every reader, and `app` is how one is said.)
func (c *Config) validateAppSharing(where string, g *GitHubConfig) []error {
	var errs []error

	for _, field := range []struct {
		name    string
		written bool
	}{
		{"app_id", g.AppID != 0},
		{"client_id", g.ClientID != ""},
		{"installation_id", g.InstallationID != 0},
		{"private_key_path", g.PrivateKeyPath != ""},
	} {
		if field.written {
			errs = append(errs, fmt.Errorf("%s.%s is written beside app %q, which are two spellings of "+
				"the App that serves this target: it is %s's, so remove it here", where, field.name, g.App, g.App))
		}
	}

	holder, ok := c.appHolderOf(g.App)
	if !ok {
		return append(errs, fmt.Errorf("%s.app names %q, which is not another target of this config "+
			"holding an App of its own; name the github block (%q) or the targets entry whose app_id, "+
			"installation_id and key serve this repository", where, g.App, DefaultTargetName))
	}

	switch {
	case g.Repository == "":
		errs = append(errs, fmt.Errorf("%s.app is written on an organization target: one App serves "+
			"several REPOSITORIES of one owner, and an organization's App is its own", where))
	case !holder.IsRepository():
		errs = append(errs, fmt.Errorf("%s.app names %s, an organization target, whose App holds the "+
			"organization's permissions; a repository shares only another repository's App", where,
			holder.Where()))
	case c.repositoryServedElsewhere(g) != "":
		// THE SAME REPOSITORY TWICE is two scale-set clients and two tier sets on
		// one repository, which the job readers refuse as ambiguous; a tier is what
		// adds runners to a repository, not a second target.
		errs = append(errs, fmt.Errorf("%s.repository %s is already served by %s; give that target "+
			"another tier rather than the repository a second target", where, g.Repository,
			c.repositoryServedElsewhere(g)))
	default:
		owner, _, _ := SplitRepository(g.Repository)
		if !strings.EqualFold(owner, holder.Owner()) {
			errs = append(errs, fmt.Errorf("%s.app names %s, whose App is installed on %s, and this "+
				"repository belongs to %s; an App's installation is on one account", where,
				holder.Where(), holder.Owner(), owner))
		}
	}

	return errs
}

// validate checks one block's identity, under the field prefix it was written
// at.
func (g *GitHubConfig) validate(where string) []error {
	var errs []error

	switch {
	case g.Org != "" && g.Repository != "":
		errs = append(errs, fmt.Errorf("%s: org and repository are both written, and a target is "+
			"exactly one of them: an organization, whose runners live in runner groups, or one "+
			"repository. Serve both by declaring two targets", where))
	case g.Repository != "":
		if err := checkRepository(where+".repository", g.Repository); err != nil {
			errs = append(errs, err)
		}
	default:
		// checkOrg rather than a non-empty test: this name is concatenated into the
		// scale-set client's URL, so a value that validates here and names a
		// different organization there is the whole failure. Its "is required"
		// wording names org because that is the block every deployment before
		// repository targets wrote; the clause after it says the alternative.
		if err := checkOrg(where+".org", g.Org); err != nil {
			if strings.TrimSpace(g.Org) == "" {
				err = fmt.Errorf("%w (or %s.repository, for a repository-scoped target)", err, where)
			}

			errs = append(errs, err)
		}
	}

	// A WORKSPACES APP IS THE BLOCK'S OWN, checked whether or not its runner App is
	// another target's; one shared with this block is refused where every target's
	// runner App is known (validateWorkspacesAppKeyPaths).
	errs = append(errs, validateWorkspacesApp(where, g.WorkspacesApp, g.AppID)...)

	// A TARGET SHARING ANOTHER'S APP WRITES NO IDENTITY: its holder's is checked
	// where it is written, and validateAppSharing refuses a second spelling here.
	if g.App != "" {
		return errs
	}

	if g.AppID <= 0 {
		errs = append(errs, fmt.Errorf("%s.app_id is required; run `billet github-app create`", where))
	}

	if g.InstallationID <= 0 {
		errs = append(errs, fmt.Errorf("%s.installation_id is required; creating an App does not "+
			"install it", where))
	}

	return errs
}

// validateTargetKeyPaths applies the identity-backend rule to every target:
// under the file backend each target names a key path, and under the store
// backend none may, because a path beside a store is two spellings of where
// the key lives.
func (c *Config) validateTargetKeyPaths() []error {
	var errs []error

	if c.Server == nil {
		// A WORKSPACES APP IS CHECKED WHEREVER IT IS WRITTEN: its key is a credential
		// of its own, against every runner key a target names.
		keyPaths := map[string]string{}

		for _, t := range c.GitHubTargets() {
			if t.PrivateKeyPath != "" {
				keyPaths[filepath.Clean(t.PrivateKeyPath)] = t.Where()
			}
		}

		return c.validateWorkspacesAppKeyPaths(keyPaths)
	}

	// A BROKER HOLDS THE KEYS, so a path beside it is a key this host was told it
	// does not hold, and nothing would read it.
	if c.Server.TokenBroker != nil {
		for _, t := range c.GitHubTargets() {
			if t.PrivateKeyPath != "" {
				errs = append(errs, fmt.Errorf("%s.private_key_path is written and server.token_broker is "+
					"set. A deployment taking its tokens from a broker holds no App key: remove the path, and "+
					"remove the file", t.Where()))
			}
		}

		return append(errs, c.validateWorkspacesAppKeyPaths(map[string]string{})...)
	}

	// ONE KEY FILE PER APP. Two targets naming one path would load one App's key
	// for two identities, and a backup would archive the same bytes as two
	// credentials; the restore planner would then publish one and refuse the
	// other behind a maintenance fence. A further repository served by the same
	// App says so with `app`, and names no path of its own (validateAppSharing).
	keyPaths := make(map[string]GitHubTarget, len(c.Targets)+1)

	for _, t := range c.GitHubTargets() {
		if !t.HoldsOwnApp() {
			continue
		}

		switch c.Server.IdentityBackendKind() {
		case IdentityFile:
			if t.PrivateKeyPath == "" {
				errs = append(errs, fmt.Errorf("%s.private_key_path is required", t.Where()))

				continue
			}

			cleaned := filepath.Clean(t.PrivateKeyPath)
			if other, dup := keyPaths[cleaned]; dup {
				errs = append(errs, fmt.Errorf("%s.private_key_path names %s, which %s already "+
					"names: every App's key is named once, and a further repository the same App "+
					"serves writes `app: %s` instead of an identity of its own", t.Where(), t.PrivateKeyPath,
					other.Where(), other.Name))
			}

			keyPaths[cleaned] = t
		case IdentitySSM:
			// TWO SPELLINGS OF ONE VALUE, WHICH THIS FILE HAS ALREADY GOT WRONG THREE
			// TIMES. With the App key in Parameter Store there is no path to read, and
			// a config carrying both would leave an operator unable to tell which one
			// the deployment is actually using — or worse, updating the one nothing
			// reads.
			if t.PrivateKeyPath != "" {
				errs = append(errs, fmt.Errorf(
					"%s.private_key_path is written and server.identity.backend is %s, which are "+
						"two spellings of where the App key lives. With this backend the key is a "+
						"SecureString under %s, so remove the path; `billet github-app create` writes "+
						"it there", t.Where(), IdentitySSM, c.Server.IdentitySSM().Prefix))
			}
		}
	}

	// AFTER EVERY RUNNER KEY IS IN THE MAP, so a workspaces key naming any target's
	// App key is refused whichever block was written first.
	runnerKeys := make(map[string]string, len(keyPaths))
	for path, t := range keyPaths {
		runnerKeys[path] = t.Where()
	}

	return append(errs, c.validateWorkspacesAppKeyPaths(runnerKeys)...)
}

// validateTierTargets checks that every tier names a target the config
// declares, and applies the per-target policy to it.
func (c *Config) validateTierTargets() []error {
	var errs []error

	targets := c.GitHubTargets()
	if len(targets) == 0 {
		// A node-only file declares no target and its tiers belong to whichever
		// the control plane resolves; there is nothing here to check against.
		return nil
	}

	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Name)
	}

	// A scale set's name is unique within the GitHub owner it lives on, keyed by
	// the target's path rather than its config name, so two targets on one
	// organization cannot both carry it either. Folded, because GitHub compares
	// owners, repositories and these names without case.
	type scaleSet struct{ path, name string }

	claimed := make(map[scaleSet]string, len(c.Tiers))

	for i := range c.Tiers {
		t := &c.Tiers[i]

		where := fmt.Sprintf("tiers[%d]", i)
		if t.Label != "" {
			where = fmt.Sprintf("tier %q", t.Label)
		}

		target, ok := c.TierTarget(t)
		if ok {
			key := scaleSet{path: strings.ToLower(target.Path()), name: strings.ToLower(t.ScaleSetName())}
			if other, dup := claimed[key]; !dup {
				claimed[key] = t.Label
			} else if other != t.Label {
				errs = append(errs, fmt.Errorf("%s: tier %q already answers to %q on %s; "+
					"a scale set's name is unique within its target", where, other, key.name, key.path))
			}
		}
		if !ok {
			if t.Target == "" {
				errs = append(errs, fmt.Errorf("%s: target is required, because this deployment "+
					"declares %d targets (%s) and a tier belongs to exactly one", where,
					len(targets), strings.Join(names, ", ")))
			} else {
				errs = append(errs, fmt.Errorf("%s: target %q is not one this config declares (%s)",
					where, t.Target, strings.Join(names, ", ")))
			}

			continue
		}

		errs = append(errs, TierTargetPolicyErrors(where, *t, target)...)
	}

	// AN ORGANIZATION'S SET ALSO TAKES ITS REPOSITORIES' JOBS, so a repository
	// target inside an organization target cannot answer to a name the
	// organization's tiers do: either set could run the repository's job.
	for i := range c.Tiers {
		t := &c.Tiers[i]

		target, ok := c.TierTarget(t)
		if !ok || !target.IsRepository() {
			continue
		}

		owner := scaleSet{path: strings.ToLower(target.Owner()), name: strings.ToLower(t.ScaleSetName())}
		if other, dup := claimed[owner]; dup {
			errs = append(errs, fmt.Errorf("tier %q answers to %q on %s, and tier %q answers to it "+
				"on the organization %s, whose scale set would take the same jobs", t.Label,
				t.ScaleSetName(), target.Path(), other, target.Owner()))
		}
	}

	return errs
}

// TierTargetPolicyErrors reports what a tier may not be under its target.
//
// A REPOSITORY TARGET IS UNTRUSTED-ONLY. A trusted tier is a non-default,
// workflow-restricted runner group, and a repository has no runner groups: its
// runners are its own, GitHub offers nothing to restrict a pool with, and so
// billet has no policy to read before a mint. Trust, a group, a workflow
// allowlist and cache interception (which requires trust) are each refused by
// name. And a tier's cache scope stays inside its target's owner — and its
// repository, for a repository target — because a cache is a trust boundary of
// the deployment and site, and one target's jobs must not be handed another
// owner's bytes.
//
// Exported because the server applies it at Run as well: alloc.New re-applies
// the pool rules on a catalogue that never went through Parse, and this is the
// rule the layer holding the target's scope can enforce for the same reason.
func TierTargetPolicyErrors(where string, t Tier, target GitHubTarget) []error {
	var errs []error

	if target.IsRepository() {
		if t.Trust.Effective() == WorkloadTrusted {
			errs = append(errs, fmt.Errorf("%s: trusted under repository target %q: a trusted "+
				"pool is a workflow-restricted runner group, and a repository has no runner "+
				"groups, so GitHub cannot restrict it; repository-scoped tiers are untrusted only",
				where, target.Name))
		}

		if t.RunnerGroup != "" {
			errs = append(errs, fmt.Errorf("%s: runner_group under repository target %q: a "+
				"repository's runners are its own and have no runner groups; leave it unset",
				where, target.Name))
		}

		if len(t.Workflows) != 0 {
			errs = append(errs, fmt.Errorf("%s: workflows under repository target %q: a workflow "+
				"allowlist is a runner-group policy, and a repository has no runner groups",
				where, target.Name))
		}

		if cache := t.EffectiveCache(); cache.Actions.Enabled &&
			cache.Publish != CachePublishDefaultBranch {
			errs = append(errs, fmt.Errorf("%s: the Actions cache under repository target %q "+
				"needs cache.publish: default-branch, because a trusted-only Actions cache "+
				"requires a trusted pool, and a repository-scoped tier cannot be one",
				where, target.Name))
		}
	}

	if scope := t.CacheScope; scope != nil {
		if scope.Owner != target.Owner() {
			errs = append(errs, fmt.Errorf("%s: cache_scope.owner %q is not target %q's owner %q; "+
				"a tier's cache scope stays inside its target's owner", where, scope.Owner,
				target.Name, target.Owner()))
		}

		if target.IsRepository() && scope.Repository != target.RepositoryName() {
			errs = append(errs, fmt.Errorf("%s: cache_scope.repository %q is not target %q's "+
				"repository %q; a repository-scoped tier's cache scope stays inside that repository",
				where, scope.Repository, target.Name, target.RepositoryName()))
		}
	}

	return errs
}
