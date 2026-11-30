package config

import (
	"fmt"
	"slices"
	"strings"
)

// CachePublish says whose writes a tier's caches publish.
type CachePublish string

const (
	// CachePublishTrustedOnly publishes what a trusted pool writes and discards
	// everything else. It is the zero value, and it is exactly the behaviour
	// before tiers[].cache existed.
	CachePublishTrustedOnly CachePublish = "trusted-only"
	// CachePublishDefaultBranch publishes what a job GitHub proves ran on its
	// repository's default branch writes, under an event GitHub itself lets
	// write there, into a namespace scoped by the pool's trust and repository.
	// Every other job reads and discards.
	CachePublishDefaultBranch CachePublish = "default-branch"
	// CachePublishOff publishes nothing.
	CachePublishOff CachePublish = "off"
)

// Effective is the policy an omitted value means.
func (p CachePublish) Effective() CachePublish {
	if p == "" {
		return CachePublishTrustedOnly
	}

	return p
}

// Valid reports whether p is one billet understands.
func (p CachePublish) Valid() bool {
	switch p.Effective() {
	case CachePublishTrustedOnly, CachePublishDefaultBranch, CachePublishOff:
		return true
	default:
		return false
	}
}

// CacheVolumeLimit is the largest cache volume a guest may be given, and the
// ceiling on every max_size.
const CacheVolumeLimit = 100 * GiB

// ActionsArchiveLimit is the largest Actions cache archive billet serves,
// GitHub's own limit.
const ActionsArchiveLimit = 10 * GiB

// Default sizes for the caches a tier enables without naming one.
const (
	DefaultDockerCacheSize = 100 * GiB
	DefaultStickyDiskSize  = 100 * GiB
	DefaultGitCacheSize    = 50 * GiB
	DefaultBazelCacheSize  = 50 * GiB
	DefaultGoCacheSize     = 20 * GiB
)

// TierCache is one tier's cache configuration, `tiers[].cache`.
//
// Every field is optional, and a tier that says nothing gets every cache it can
// have, publishing by its trust; Tier.EffectiveCache says what that is.
type TierCache struct {
	Publish     CachePublish  `yaml:"publish,omitempty"`
	Docker      *CacheToggle  `yaml:"docker,omitempty"`
	StickyDisks *CacheToggle  `yaml:"sticky_disks,omitempty"`
	Actions     *ActionsCache `yaml:"actions,omitempty"`
	Git         *CacheToggle  `yaml:"git,omitempty"`
	Bazel       *CacheToggle  `yaml:"bazel,omitempty"`
	Go          *GoCache      `yaml:"go,omitempty"`
	Npm         *NpmCache     `yaml:"npm,omitempty"`
}

// CacheToggle turns one cache on or off and bounds its size.
type CacheToggle struct {
	// Enabled is a pointer so an omitted value takes the cache's own default.
	Enabled *bool    `yaml:"enabled,omitempty"`
	MaxSize ByteSize `yaml:"max_size,omitempty"`
}

// ActionsCache configures the transparent Actions cache.
type ActionsCache struct {
	Enabled    *bool    `yaml:"enabled,omitempty"`
	MaxArchive ByteSize `yaml:"max_archive,omitempty"`
}

// NpmCache configures the node's cache of the public npm registry (ADR-020).
//
// IT HAS NO SIZE OF ITS OWN: the store is the node's, shared by every tier on it,
// because what it holds is what the registry gives anyone without a credential.
type NpmCache struct {
	// Enabled, when omitted, is on wherever the tier can have it, a Linux tier on
	// firecracker or ec2, as every other cache is; false turns it off for a tier whose
	// jobs run a client the node's authority does not reach, which fails rather
	// than missing (ADR-020).
	Enabled *bool `yaml:"enabled,omitempty"`
}

// GoCache configures the Go build cache and, opt-in, its test results.
type GoCache struct {
	Enabled *bool    `yaml:"enabled,omitempty"`
	MaxSize ByteSize `yaml:"max_size,omitempty"`
	// TestResults publishes `go test` results. Off, jobs run with
	// GOFLAGS=-count=1, because a cached pass hides a test that depends on
	// something outside its inputs.
	TestResults bool `yaml:"test_results,omitempty"`
}

// CacheKind names one cache. The strings are the kill switch's vocabulary.
type CacheKind string

const (
	CacheDocker  CacheKind = "docker"
	CacheSticky  CacheKind = "sticky"
	CacheActions CacheKind = "actions"
	CacheGit     CacheKind = "git"
	CacheBazel   CacheKind = "bazel"
	CacheGo      CacheKind = "go"
	CacheNpm     CacheKind = "npm"
)

// CacheKinds are every cache billet serves, in the order reports list them.
var CacheKinds = []CacheKind{CacheDocker, CacheSticky, CacheActions, CacheGit, CacheBazel, CacheGo, CacheNpm}

// Valid reports whether k names a cache.
func (k CacheKind) Valid() bool {
	for _, known := range CacheKinds {
		if k == known {
			return true
		}
	}

	return false
}

// CacheSetting is one cache's effective setting.
type CacheSetting struct {
	Enabled bool     `json:"enabled"`
	MaxSize ByteSize `json:"max_size,omitempty"`
}

// CacheSpec is a tier's effective cache configuration, every default applied.
// It is what travels to a node, so a node needs no copy of the rules.
type CacheSpec struct {
	Publish CachePublish `json:"publish"`
	// KeepLogs says the node keeps this tier's jobs' step logs (tiers[].logs.keep). It
	// travels here because this is what a node is told of what it serves a tier's guests,
	// and an older node ignoring it keeps none, which is doing less.
	KeepLogs bool `json:"keep_logs,omitempty"`
	// Owner and Repository are the canonical scope of a default-branch
	// namespace: the tier's cache_scope, or its repository target. Empty
	// under trusted-only, whose keys are scoped by the deployment and site
	// alone, as they always were.
	Owner         string       `json:"owner,omitempty"`
	Repository    string       `json:"repository,omitempty"`
	Docker        CacheSetting `json:"docker"`
	StickyDisks   CacheSetting `json:"sticky_disks"`
	Actions       CacheSetting `json:"actions"`
	Git           CacheSetting `json:"git"`
	Bazel         CacheSetting `json:"bazel"`
	Go            CacheSetting `json:"go"`
	GoTestResults bool         `json:"go_test_results,omitempty"`
	// Npm is the node's npm registry cache. A bool, omitted when off, so a tier
	// without it encodes as it did before the field existed.
	Npm bool `json:"npm,omitempty"`
}

// Setting is the effective setting of one kind.
func (s CacheSpec) Setting(kind CacheKind) CacheSetting {
	switch kind {
	case CacheDocker:
		return s.Docker
	case CacheSticky:
		return s.StickyDisks
	case CacheActions:
		return s.Actions
	case CacheGit:
		return s.Git
	case CacheBazel:
		return s.Bazel
	case CacheGo:
		return s.Go
	case CacheNpm:
		return CacheSetting{Enabled: s.Npm}
	default:
		return CacheSetting{}
	}
}

// NeedsCacheAwareNode reports whether a node too old to read the tier's cache
// block would do MORE with its caches than the tier allows. Such a node ignores
// the block and applies the rule every tier had before it: a trusted pool
// publishes what it writes and an untrusted one publishes nothing, with the
// Docker store and sticky disks at their default sizes, interception as
// `intercept` says, and no Git, Bazel or Go cache.
//
// DOING LESS IS SAFE AND DOING MORE IS NOT, for reads as for writes. A cache
// the older node does not serve leaves the job cold, which needs no refusing.
// But a default-branch tier's namespace is its repository's, and the older
// node would attach the pool's pre-#226 keys instead, which other repositories'
// jobs wrote: more to read than the tier allows. So every default-branch tier
// needs a node that reads the block, as do a trusted pool told to publish
// nothing, a Docker store or sticky disk turned off or held smaller, and an
// Actions archive held below GitHub's limit.
func (t Tier) NeedsCacheAwareNode() bool {
	s := t.EffectiveCache()

	return s.Publish == CachePublishDefaultBranch ||
		t.Trust.Effective() == WorkloadTrusted && s.Publish != CachePublishTrustedOnly ||
		s.Docker != (CacheSetting{Enabled: true, MaxSize: DefaultDockerCacheSize}) ||
		s.StickyDisks != (CacheSetting{Enabled: true, MaxSize: DefaultStickyDiskSize}) ||
		s.Actions.MaxSize != ActionsArchiveLimit
}

// EffectiveCache is the tier's cache configuration with every default applied.
//
// `intercept: true` is the deprecated spelling of `cache.actions.enabled`, and
// reads as it.
//
// EVERY CACHE IS ON BY DEFAULT WHERE THE TIER CAN HAVE IT. The Docker store and
// sticky disks are on for every tier; the Git cache for a tier whose guest the
// node controls (servesGuestCaches), and the Bazel and Go caches for such a tier
// that can also publish what they hold (publishesContent); the Actions cache where
// its scope rules already hold (actionsByDefault). Go test results stay off by
// default, because caching them lets `go test` skip a test whose inputs did not
// change, which is a change to what a job runs, not only to how fast. A cache
// off by default is off, never refused: only a cache a tier turns on explicitly
// is held to where it can run.
//
// THE PUBLICATION RULE DEFAULTS BY TRUST. A trusted pool publishes what it
// writes, as it always has. An untrusted pool with a static repository
// publishes from its default branch, which is the most an untrusted pool can
// safely publish; one without a repository cannot prove whose default branch
// it ran on and publishes nothing.
func (t Tier) EffectiveCache() CacheSpec {
	c := t.Cache
	if c == nil {
		c = &TierCache{}
	}

	guest := t.servesGuestCaches()
	publish := t.defaultPublish(c.Publish)
	// THE GO AND BAZEL CACHES ARE ON BY DEFAULT ONLY WHERE THE TIER CAN WARM THEM.
	// Their keys are scoped by trust, so an untrusted pool that publishes nothing
	// reads a key nobody ever writes, and every build is cold. That is worse than
	// no billet cache at all: GOCACHEPROG takes precedence over GOCACHE, so the
	// build cache a workflow restores itself (setup-go, golangci-lint) is ignored.
	// Measured 2026-10-04 on the reference deployment: an untrusted, unscoped
	// tier's Go cache was cold 177 times and warm never in a day, and lint jobs
	// that had fit their ten minutes ran out of time.
	content := guest && t.publishesContent(publish)
	spec := CacheSpec{
		Publish:     publish,
		Docker:      toggle(c.Docker, true, DefaultDockerCacheSize),
		StickyDisks: toggle(c.StickyDisks, true, DefaultStickyDiskSize),
		Git:         toggle(c.Git, guest, DefaultGitCacheSize),
		Bazel:       toggle(c.Bazel, content, DefaultBazelCacheSize),
	}
	spec.Actions = CacheSetting{Enabled: t.Intercept || guest && t.actionsByDefault(spec.Publish),
		MaxSize: ActionsArchiveLimit}
	if c.Actions != nil {
		if c.Actions.Enabled != nil {
			spec.Actions.Enabled = *c.Actions.Enabled
		}
		if c.Actions.MaxArchive > 0 {
			spec.Actions.MaxSize = c.Actions.MaxArchive
		}
	}
	if c.Go != nil {
		spec.Go = toggle(&CacheToggle{Enabled: c.Go.Enabled, MaxSize: c.Go.MaxSize}, content,
			DefaultGoCacheSize)
		spec.GoTestResults = spec.Go.Enabled && c.Go.TestResults
	} else {
		spec.Go = CacheSetting{Enabled: content, MaxSize: DefaultGoCacheSize}
	}
	// ON BY DEFAULT WHERE THE TIER CAN HAVE IT, as ADR-013 has every cache, since
	// 2026-10-25 (ADR-020). Named, it is what it says wherever the tier runs, as
	// an explicit enable of any guest cache is: InterceptionErrors refuses it
	// where the node cannot serve it, rather than its being quietly off.
	spec.Npm = guest
	if c.Npm != nil && c.Npm.Enabled != nil {
		spec.Npm = *c.Npm.Enabled
	}
	if spec.Publish == CachePublishDefaultBranch && t.CacheScope != nil {
		spec.Owner, spec.Repository = t.CacheScope.Owner, t.CacheScope.Repository
	}
	spec.KeepLogs = t.Logs != nil && t.Logs.Keep

	return spec
}

// servesGuestCaches reports whether the node controls this tier's guest the way
// the Git, Bazel, Go and Actions caches need: a Linux Firecracker or EC2 guest and
// no other backend.
func (t Tier) servesGuestCaches() bool {
	providers := t.AcceptableProviders()

	return len(providers) == 1 && serveGuestCaches(providers[0]) && t.GuestOS == GuestLinux
}

// WithoutGuestCaches is this spec with what the node serves to a guest it controls
// turned off, for a node too old to give it to the guest it launches: doing less.
func (s CacheSpec) WithoutGuestCaches() CacheSpec {
	s.Actions.Enabled = false
	s.Git.Enabled = false
	s.Bazel.Enabled = false
	s.Go.Enabled = false
	s.GoTestResults = false
	s.Npm = false

	return s
}

// defaultPublish is the tier's publication rule, its own or the default by
// trust.
func (t Tier) defaultPublish(publish CachePublish) CachePublish {
	if publish != "" {
		return publish.Effective()
	}
	if t.Trust.Effective() == WorkloadUntrusted && t.hasRepositoryScope() {
		return CachePublishDefaultBranch
	}

	return CachePublishTrustedOnly
}

// publishesContent reports whether a content cache keyed by this tier's trust
// can ever be written: a trusted pool under trusted-only, or any pool from its
// default branch.
func (t Tier) publishesContent(publish CachePublish) bool {
	switch publish {
	case CachePublishDefaultBranch:
		return true
	case CachePublishTrustedOnly:
		return t.Trust.Effective() == WorkloadTrusted
	default:
		return false
	}
}

func (t Tier) hasRepositoryScope() bool {
	return t.CacheScope != nil && t.CacheScope.Owner != "" && t.CacheScope.Repository != ""
}

// actionsByDefault reports whether the Actions cache's scope rules already
// hold, so that turning it on by default refuses nothing: a default-branch
// namespace needs the repository, a trusted-only one the workflow the runner
// group admits.
func (t Tier) actionsByDefault(publish CachePublish) bool {
	if !t.hasRepositoryScope() {
		return false
	}
	switch {
	case publish == CachePublishDefaultBranch:
		return true
	case publish == CachePublishTrustedOnly && t.Trust.Effective() == WorkloadTrusted:
		return t.CacheScope.WorkflowRef != "" && slices.Contains(t.Workflows, t.CacheScope.WorkflowRef)
	default:
		return false
	}
}

// explicitGuestCaches names the node-served caches a tier turns on itself,
// which are the ones held to where they can run: a default that cannot run is
// simply off.
func (t Tier) explicitGuestCaches() []CacheKind {
	var kinds []CacheKind
	c := t.Cache
	on := func(toggle *CacheToggle) bool { return toggle != nil && toggle.Enabled != nil && *toggle.Enabled }
	if t.Intercept || c != nil && c.Actions != nil && c.Actions.Enabled != nil && *c.Actions.Enabled {
		kinds = append(kinds, CacheActions)
	}
	if c == nil {
		return kinds
	}
	if on(c.Git) {
		kinds = append(kinds, CacheGit)
	}
	if on(c.Bazel) {
		kinds = append(kinds, CacheBazel)
	}
	if c.Go != nil && c.Go.Enabled != nil && *c.Go.Enabled {
		kinds = append(kinds, CacheGo)
	}
	if c.Npm != nil && c.Npm.Enabled != nil && *c.Npm.Enabled {
		kinds = append(kinds, CacheNpm)
	}

	return kinds
}

func toggle(t *CacheToggle, enabled bool, size ByteSize) CacheSetting {
	setting := CacheSetting{Enabled: enabled, MaxSize: size}
	if t == nil {
		return setting
	}
	if t.Enabled != nil {
		setting.Enabled = *t.Enabled
	}
	if t.MaxSize > 0 {
		setting.MaxSize = t.MaxSize
	}

	return setting
}

// NeedsRunEvidence reports whether any tier publishes from a default branch.
func (c *Config) NeedsRunEvidence() bool {
	for i := range c.Tiers {
		if c.Tiers[i].EffectiveCache().Publish == CachePublishDefaultBranch {
			return true
		}
	}

	return false
}

// TargetNeedsRunEvidence reports whether a tier of the named target publishes
// from a default branch, which is what asks that target's GitHub App for
// `actions: read`. PER TARGET, because each target's tokens carry their own grant
// and one target's cache policy must not make another's minimal App look
// deficient; an App several targets share is verified for the most any needs.
func (c *Config) TargetNeedsRunEvidence(name string) bool {
	for i := range c.Tiers {
		target, ok := c.TierTarget(&c.Tiers[i])
		if ok && target.Name == name &&
			c.Tiers[i].EffectiveCache().Publish == CachePublishDefaultBranch {
			return true
		}
	}

	return false
}

// TargetNeedsActionsWrite reports whether a tier of the named target re-runs a
// job billet disrupted or recovers one GitHub stopped offering, which is what asks
// that target's GitHub App for `actions: write`. PER TARGET for
// TargetNeedsRunEvidence's reason, and it is a wider grant than that one, so a
// target with no such tier refuses it.
func (c *Config) TargetNeedsActionsWrite(name string) bool {
	for i := range c.Tiers {
		target, ok := c.TierTarget(&c.Tiers[i])
		if ok && target.Name == name && (c.Tiers[i].DisruptedReruns() > 0 || c.Tiers[i].RecoversStranded()) {
			return true
		}
	}

	return false
}

// NeedsGuestCacheServices reports whether a tier enables a cache that is
// served by the node for a guest the node controls: the Actions cache, the Git
// proxy, the Bazel and Go caches and the npm registry cache.
func (s CacheSpec) NeedsGuestCacheServices() bool {
	return s.Actions.Enabled || s.Git.Enabled || s.Bazel.Enabled || s.Go.Enabled || s.Npm
}

// materializeCacheScope writes a repository target's identity as the cache
// scope of a tier that names none and publishes from its default branch, or
// would by default: an untrusted tier that sets no publication rule.
func (c *Config) materializeCacheScope() {
	for i := range c.Tiers {
		t := &c.Tiers[i]
		// A WINDOWS GUEST HAS NO CLIENT FOR ANY CACHE, and a scope nobody wrote would be
		// refused as though they had (windowsTierErrors).
		if t.CacheScope != nil || t.GuestOS == GuestWindows {
			continue
		}
		publish := CachePublish("")
		if t.Cache != nil {
			publish = t.Cache.Publish
		}
		if publish.Effective() != CachePublishDefaultBranch &&
			(publish != "" || t.Trust.Effective() != WorkloadUntrusted) {
			continue
		}
		target, ok := c.TierTarget(t)
		if !ok || !target.IsRepository() {
			continue
		}
		t.CacheScope = &CacheScope{Owner: target.Owner(), Repository: target.RepositoryName()}
	}
}

// cachePolicyErrors reports what a tier's cache block may not say.
func (t Tier) cachePolicyErrors(where string) []error {
	var errs []error

	c := t.Cache
	if c != nil {
		if !c.Publish.Valid() {
			errs = append(errs, fmt.Errorf("%s: cache.publish %q is not one of [%s %s %s]", where,
				c.Publish, CachePublishTrustedOnly, CachePublishDefaultBranch, CachePublishOff))
		}
		if c.Actions != nil && t.Intercept {
			errs = append(errs, fmt.Errorf("%s: intercept and cache.actions both configure the "+
				"Actions cache; intercept is the deprecated spelling, so keep cache.actions only", where))
		}
		// IN A FIXED ORDER, so the same file is refused with the same words every
		// time: a map here once made the order of two refusals a coin toss (found
		// by fuzzing, 2026-10-08).
		for _, volume := range []struct {
			name string
			size ByteSize
		}{
			{"docker", sizeOf(c.Docker)}, {"sticky_disks", sizeOf(c.StickyDisks)},
			{"git", sizeOf(c.Git)}, {"bazel", sizeOf(c.Bazel)},
		} {
			if volume.size < 0 || volume.size > CacheVolumeLimit {
				errs = append(errs, fmt.Errorf("%s: cache.%s.max_size %s is outside (0, %s]",
					where, volume.name, volume.size, CacheVolumeLimit))
			}
		}
		if c.Go != nil && (c.Go.MaxSize < 0 || c.Go.MaxSize > CacheVolumeLimit) {
			errs = append(errs, fmt.Errorf("%s: cache.go.max_size %s is outside (0, %s]",
				where, c.Go.MaxSize, CacheVolumeLimit))
		}
		if c.Go != nil && c.Go.TestResults && (c.Go.Enabled == nil || !*c.Go.Enabled) {
			errs = append(errs, fmt.Errorf("%s: cache.go.test_results needs cache.go.enabled", where))
		}
		if c.Actions != nil && (c.Actions.MaxArchive < 0 || c.Actions.MaxArchive > ActionsArchiveLimit) {
			errs = append(errs, fmt.Errorf("%s: cache.actions.max_archive %s is outside (0, %s]",
				where, c.Actions.MaxArchive, ActionsArchiveLimit))
		}
	}

	spec := t.EffectiveCache()
	if spec.Publish == CachePublishDefaultBranch && !t.inventoryOnly &&
		(t.CacheScope == nil || t.CacheScope.Owner == "" || t.CacheScope.Repository == "") {
		errs = append(errs, fmt.Errorf("%s: cache.publish: default-branch needs a static "+
			"repository, a repository target or cache_scope.owner and cache_scope.repository, "+
			"because a pooled runner's caches are attached before GitHub chooses its job", where))
	}

	return errs
}

func sizeOf(t *CacheToggle) ByteSize {
	if t == nil {
		return 0
	}

	return t.MaxSize
}

// CheckCacheScopeSegment reports why a name cannot be one component of a cache
// namespace, or nil.
func CheckCacheScopeSegment(name string) error {
	if name == "" || strings.TrimSpace(name) != name || len(name) > 100 ||
		strings.ContainsAny(name, "/\\\x00\r\n") || name == "." || name == ".." {
		return fmt.Errorf("%q must be one trimmed path component no longer than 100 bytes", name)
	}

	return nil
}
