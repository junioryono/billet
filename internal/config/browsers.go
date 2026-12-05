package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// BrowsersConfig is `server.browsers`: application browser sessions (#1022), each a
// fork of a browser golden in a network namespace of its own, started for an
// application's run and destroyed after it. Absent, this control plane builds no
// browser golden and starts no session, and still settles every session an earlier
// configuration left, since a session's compute is released only on proof.
type BrowsersConfig struct {
	// GoldenImages are the images a browser golden may boot. A build of any other is
	// refused, and an empty list refuses every build.
	GoldenImages []string `yaml:"golden_images,omitempty"`
	// MaxVCPU and MaxMemory bound one browser golden's shape, and so every session
	// restored from it, which runs at exactly that shape.
	MaxVCPU   int      `yaml:"max_vcpu,omitempty"`
	MaxMemory ByteSize `yaml:"max_memory,omitempty"`
	// IdleTimeout is how long a session may go without activity before its release is
	// asked, when its request names none, and MaxIdleTimeout the most a request may
	// name. Absent, 5m and 30m.
	IdleTimeout    string `yaml:"idle_timeout,omitempty"`
	MaxIdleTimeout string `yaml:"max_idle_timeout,omitempty"`
	// InteractiveIdleTimeout and MaxInteractiveIdleTimeout are the same for an
	// interactive session, one a person signs in through its live view and whose viewer
	// keeps it in use: a person is slower than a program. Absent, 15m and 2h.
	InteractiveIdleTimeout    string `yaml:"interactive_idle_timeout,omitempty"`
	MaxInteractiveIdleTimeout string `yaml:"max_interactive_idle_timeout,omitempty"`
	// Lifetime is how long a session may run at all before its release is asked, when
	// its request names none, and MaxLifetime the most a request may name. Absent, 1h
	// and 24h.
	Lifetime    string `yaml:"lifetime,omitempty"`
	MaxLifetime string `yaml:"max_lifetime,omitempty"`
	// StartTimeout is how long a session's start may go unproved before its release is
	// asked as a failed start. Absent, 3m.
	StartTimeout string `yaml:"start_timeout,omitempty"`
	// Contexts keeps an application's saved browser state between its sessions (#1023).
	// Absent, a session that names a context is refused.
	Contexts *BrowserContextsConfig `yaml:"contexts,omitempty"`
	// Sites are the only sites a session runs on, each one of `sites:` (#1469's follow-up for a
	// deployment whose end users' sessions must stay off a home node): a session is placed only
	// on a node registered at one of them, delivered only to a process at one, and one placed
	// on another and not yet started is released. Absent, every site; listed empty, refused.
	Sites []string `yaml:"sites,omitempty"`
	// ViewBandwidth is each live view's budget a second (#1026): the screencast frames
	// the edge carries to one viewer, held between frames, the engine dropping what it
	// holds back. Absent, DefaultViewBandwidth; from MinViewBandwidth to MaxViewBandwidth,
	// so a zero written is refused rather than taken for absent.
	ViewBandwidth *ByteSize `yaml:"view_bandwidth,omitempty"`
}

// A live view's bandwidth (#1026): the default, and the least and most it may be. Less
// than the least starves a view of a page that changes; more than the most is no budget.
const (
	DefaultViewBandwidth = 4 * MiB
	MinViewBandwidth     = 256 * KiB
	MaxViewBandwidth     = 64 * MiB
)

// OffersSite says whether a session may run at site: every site when b names none, and
// otherwise only those it lists, never a host that names no site.
func (b *BrowsersConfig) OffersSite(site string) bool {
	if b == nil || b.Sites == nil {
		return true
	}

	return site != "" && slices.Contains(b.Sites, site)
}

// checkBrowserSitesWritten refuses a server.browsers.sites key written with no list after it:
// `sites:` alone, `sites: ~`, or a list whose every entry was commented out or rendered empty by
// a template. yaml.v3 decodes each to the same nil slice as an absent key, which offers every
// site, so only the document itself tells them apart (measured 2026-12-05: neither a type's own
// UnmarshalYAML nor a *yaml.Node field sees a null value). A document that does not parse is
// left to the strict decode, which reports it.
func checkBrowserSitesWritten(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil //nolint:nilerr // the strict decode reports a document that does not parse
	}

	node := &doc
	if node.Kind == yaml.DocumentNode && len(node.Content) == 1 {
		node = node.Content[0]
	}

	for _, key := range []string{"server", "browsers", "sites"} {
		if node = mappingValue(node, key); node == nil {
			return nil
		}
	}

	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: server.browsers.sites must be a list of declared sites; leave the key out for "+
			"sessions on every site", node.Line)
	}

	// AND EVERY ENTRY A NAME: a stray `-` is a null entry, which may decode to nothing at all.
	for i, entry := range node.Content {
		if entry.Kind != yaml.ScalarNode || entry.Tag == "!!null" {
			return fmt.Errorf("line %d: server.browsers.sites[%d] names no site", entry.Line, i)
		}
	}

	return nil
}

// mappingValue is the value key names in mapping node, nil when node is no mapping or names
// no such key.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}

	return nil
}

// EffectiveViewBandwidth is each live view's budget in force, in bytes a second.
func (b *BrowsersConfig) EffectiveViewBandwidth() ByteSize {
	if b == nil || b.ViewBandwidth == nil {
		return DefaultViewBandwidth
	}

	return *b.ViewBandwidth
}

// The browser sessions' timeouts when server.browsers names none.
const (
	DefaultBrowserIdleTimeout               = 5 * time.Minute
	DefaultBrowserMaxIdleTimeout            = 30 * time.Minute
	DefaultBrowserInteractiveIdleTimeout    = 15 * time.Minute
	DefaultBrowserMaxInteractiveIdleTimeout = 2 * time.Hour
	DefaultBrowserLifetime                  = time.Hour
	DefaultBrowserMaxLifetime               = 24 * time.Hour
	DefaultBrowserStartTimeout              = 3 * time.Minute
)

// MinBrowserTimeout is the least any browser session timeout may be, configured or
// asked: less ends a session before a start could be proved.
const MinBrowserTimeout = 30 * time.Second

// BrowserTimeouts are the timeouts in force.
type BrowserTimeouts struct {
	Idle, MaxIdle, InteractiveIdle, MaxInteractiveIdle, Lifetime, MaxLifetime, Start time.Duration
}

// IdleFor is the idle timeout a session takes when its request names none, and the
// most it may name: an interactive session's, or any other's.
func (t BrowserTimeouts) IdleFor(interactive bool) (time.Duration, time.Duration) {
	if interactive {
		return t.InteractiveIdle, t.MaxInteractiveIdle
	}

	return t.Idle, t.MaxIdle
}

// Timeouts is the timeouts in force: each configured one, or its default. Validation
// has refused a value that does not parse.
func (b *BrowsersConfig) Timeouts() BrowserTimeouts {
	if b == nil {
		return BrowserTimeouts{Idle: DefaultBrowserIdleTimeout, MaxIdle: DefaultBrowserMaxIdleTimeout,
			InteractiveIdle: DefaultBrowserInteractiveIdleTimeout, MaxInteractiveIdle: DefaultBrowserMaxInteractiveIdleTimeout,
			Lifetime: DefaultBrowserLifetime, MaxLifetime: DefaultBrowserMaxLifetime, Start: DefaultBrowserStartTimeout}
	}

	return BrowserTimeouts{
		Idle:               orDefault(b.IdleTimeout, DefaultBrowserIdleTimeout),
		MaxIdle:            orDefault(b.MaxIdleTimeout, DefaultBrowserMaxIdleTimeout),
		InteractiveIdle:    orDefault(b.InteractiveIdleTimeout, DefaultBrowserInteractiveIdleTimeout),
		MaxInteractiveIdle: orDefault(b.MaxInteractiveIdleTimeout, DefaultBrowserMaxInteractiveIdleTimeout),
		Lifetime:           orDefault(b.Lifetime, DefaultBrowserLifetime),
		MaxLifetime:        orDefault(b.MaxLifetime, DefaultBrowserMaxLifetime),
		Start:              orDefault(b.StartTimeout, DefaultBrowserStartTimeout),
	}
}

func orDefault(raw string, def time.Duration) time.Duration {
	if raw == "" {
		return def
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		return def
	}

	return d
}

// AllowsGoldenImage reports whether a browser golden may boot image.
func (b *BrowsersConfig) AllowsGoldenImage(image string) bool {
	if b == nil {
		return false
	}

	for _, allowed := range b.GoldenImages {
		if allowed == image {
			return true
		}
	}

	return false
}

// FitsGoldenShape reports why a browser golden of this shape is refused, or nil.
func (b *BrowsersConfig) FitsGoldenShape(vcpu int, memory ByteSize) error {
	if b == nil {
		return fmt.Errorf("server.browsers is not configured, so this control plane builds no browser golden")
	}

	switch {
	case vcpu <= 0 || memory <= 0:
		return fmt.Errorf("a golden's vcpu and memory must both be positive, got %d and %s", vcpu, memory)
	case b.MaxVCPU > 0 && vcpu > b.MaxVCPU:
		return fmt.Errorf("a browser golden of %d vCPU is more than server.browsers.max_vcpu (%d)", vcpu, b.MaxVCPU)
	case b.MaxMemory > 0 && memory > b.MaxMemory:
		return fmt.Errorf("a browser golden of %s is more than server.browsers.max_memory (%s)", memory,
			b.MaxMemory)
	}

	return nil
}

// MaxBrowserImage is the longest image a browser golden may boot: its scope, "browser:"
// and the image, is at most 256 bytes, as a node records one.
const MaxBrowserImage = 256 - len("browser:")

// BrowserImageScoped says a browser golden of image has a scope a node can record:
// printable ASCII, at most MaxBrowserImage bytes.
func BrowserImageScoped(image string) bool {
	if image == "" || len(image) > MaxBrowserImage {
		return false
	}

	for i := range len(image) {
		if image[i] < 0x20 || image[i] > 0x7e {
			return false
		}
	}

	return true
}

// validateBrowsers checks `server.browsers`.
func (c *Config) validateBrowsers() []error {
	if c.Server == nil || c.Server.Browsers == nil {
		return nil
	}

	b := c.Server.Browsers

	var errs []error

	parsed := map[string]time.Duration{}

	for _, f := range []struct {
		key, raw string
	}{
		{"idle_timeout", b.IdleTimeout}, {"max_idle_timeout", b.MaxIdleTimeout},
		{"interactive_idle_timeout", b.InteractiveIdleTimeout},
		{"max_interactive_idle_timeout", b.MaxInteractiveIdleTimeout}, {"lifetime", b.Lifetime},
		{"max_lifetime", b.MaxLifetime}, {"start_timeout", b.StartTimeout},
	} {
		if f.raw == "" {
			continue
		}

		d, err := time.ParseDuration(f.raw)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.browsers.%s %q is not a Go duration such as 5m", f.key, f.raw))
		case d < MinBrowserTimeout:
			errs = append(errs, fmt.Errorf("server.browsers.%s %s is under %s, which would end a session before "+
				"its start could be proved", f.key, d, MinBrowserTimeout))
		default:
			parsed[f.key] = d
		}
	}

	// A DEFAULT WITHIN ITS CEILING, or every request that names none is refused.
	if len(errs) == 0 {
		t := b.Timeouts()

		if t.Idle > t.MaxIdle {
			errs = append(errs, fmt.Errorf("server.browsers.idle_timeout %s is more than max_idle_timeout %s",
				t.Idle, t.MaxIdle))
		}

		if t.InteractiveIdle > t.MaxInteractiveIdle {
			errs = append(errs, fmt.Errorf("server.browsers.interactive_idle_timeout %s is more than "+
				"max_interactive_idle_timeout %s", t.InteractiveIdle, t.MaxInteractiveIdle))
		}

		if t.Lifetime > t.MaxLifetime {
			errs = append(errs, fmt.Errorf("server.browsers.lifetime %s is more than max_lifetime %s", t.Lifetime,
				t.MaxLifetime))
		}
	}

	if b.MaxVCPU < 0 {
		errs = append(errs, fmt.Errorf("server.browsers.max_vcpu must not be negative, got %d", b.MaxVCPU))
	}

	if b.MaxMemory < 0 {
		errs = append(errs, fmt.Errorf("server.browsers.max_memory must not be negative, got %s", b.MaxMemory))
	}

	if v := b.ViewBandwidth; v != nil && (*v < MinViewBandwidth || *v > MaxViewBandwidth) {
		errs = append(errs, fmt.Errorf("server.browsers.view_bandwidth %s is not from %s to %s a second", *v,
			MinViewBandwidth, MaxViewBandwidth))
	}

	seen := make(map[string]bool, len(b.GoldenImages))

	for i, image := range b.GoldenImages {
		where := fmt.Sprintf("server.browsers.golden_images[%d]", i)

		switch {
		case strings.TrimSpace(image) == "":
			errs = append(errs, fmt.Errorf("%s is empty", where))
		case strings.TrimSpace(image) != image:
			// AN IDENTITY IS REFUSED, NEVER NORMALISED.
			errs = append(errs, fmt.Errorf("%s %q has surrounding whitespace", where, image))
		case seen[image]:
			errs = append(errs, fmt.Errorf("%s %q is listed twice", where, image))
		case !BrowserImageScoped(image):
			// ITS GOLDEN'S SCOPE IS "browser:" AND IT, which a node records beside the golden's
			// disk and compares exactly: printable ASCII, at most 256 bytes.
			errs = append(errs, fmt.Errorf("%s is more than %d bytes or holds a byte outside printable ASCII, so "+
				"its golden's scope could not be recorded", where, MaxBrowserImage))
		}

		seen[image] = true
	}

	return errs
}

// BrowserContextsConfig is `server.browsers.contexts`: where an application's saved
// browser state (#1023) is kept, each version sealed before it leaves the control plane.
// Absent, this control plane keeps no context: a session that names one is refused, and
// nothing is saved.
type BrowserContextsConfig struct {
	// Store is the one object store a context's versions are kept in.
	Store BrowserContextStore `yaml:"store"`
	// SaveTimeout bounds a persisting session's save, from its release: past it the
	// session is released without one, its version failed. Absent, 10m.
	SaveTimeout string `yaml:"save_timeout,omitempty"`
	// KeepAlive lets an application keep its contexts signed in (#1032): on a schedule
	// billet starts a short persisting session of a context, probes whether it is still
	// signed in, and saves it only on a proved sign-in. Absent, a keep-alive is refused.
	KeepAlive *BrowserKeepAliveConfig `yaml:"keep_alive,omitempty"`
}

// BrowserKeepAliveConfig is `server.browsers.contexts.keep_alive` (#1032).
type BrowserKeepAliveConfig struct {
	// MinEvery and MaxEvery bound a keep-alive's interval. Absent, 6h and 720h; MinEvery is
	// at least 1h.
	MinEvery string `yaml:"min_every,omitempty"`
	MaxEvery string `yaml:"max_every,omitempty"`
	// Window and MaxPerWindow are the deployment's cap: no more keep-alive sessions start
	// within any Window than MaxPerWindow, and each slot is spread across a Window's
	// jitter. Absent, 1h and 60. A session egresses through its node's address until #1027
	// records a run's own, so the cap is the deployment's, which no one address can pass.
	Window       string `yaml:"window,omitempty"`
	MaxPerWindow int    `yaml:"max_per_window,omitempty"`
	// Lifetime bounds a keep-alive's session, which asks its release however its run went;
	// ProbeTimeout bounds its probe. Absent, 10m and 60s.
	Lifetime     string `yaml:"lifetime,omitempty"`
	ProbeTimeout string `yaml:"probe_timeout,omitempty"`
}

// The keep-alive's defaults and bounds.
const (
	DefaultKeepAliveMinEvery     = 6 * time.Hour
	DefaultKeepAliveMaxEvery     = 30 * 24 * time.Hour
	DefaultKeepAliveWindow       = time.Hour
	DefaultKeepAliveMaxPerWindow = 60
	DefaultKeepAliveLifetime     = 10 * time.Minute
	DefaultKeepAliveProbeTimeout = time.Minute
	// MinKeepAliveEvery is the shortest interval a deployment may allow: a keep-alive is a
	// whole session, never a heartbeat.
	MinKeepAliveEvery = time.Hour
	// MaxBrowserProbeTimeout is the longest a probe may take, the engine's own bound
	// (guestbrowser.MaxProbeWithin, held equal by a test).
	MaxBrowserProbeTimeout = 2 * time.Minute
	// MinBrowserProbeTimeout is the shortest, the engine's own (guestbrowser.MinProbeWithin,
	// held equal by a test): a probe given less could only answer unknown.
	MinBrowserProbeTimeout = 10 * time.Second
	// MaxKeepAliveWindow is the longest window: a window's starts are counted from runs the
	// ledger keeps for 30 days.
	MaxKeepAliveWindow = 24 * time.Hour
)

// KeepAliveSettings are a keep-alive's settings in force, the defaults filled.
type KeepAliveSettings struct {
	MinEvery, MaxEvery, Window, Lifetime, ProbeTimeout time.Duration
	MaxPerWindow                                       int
}

// Settings is k's settings in force; nil is the defaults.
func (k *BrowserKeepAliveConfig) Settings() KeepAliveSettings {
	if k == nil {
		k = &BrowserKeepAliveConfig{}
	}

	n := k.MaxPerWindow
	if n == 0 {
		n = DefaultKeepAliveMaxPerWindow
	}

	return KeepAliveSettings{
		MinEvery: orDefault(k.MinEvery, DefaultKeepAliveMinEvery), MaxEvery: orDefault(k.MaxEvery,
			DefaultKeepAliveMaxEvery),
		Window: orDefault(k.Window, DefaultKeepAliveWindow), Lifetime: orDefault(k.Lifetime, DefaultKeepAliveLifetime),
		ProbeTimeout: orDefault(k.ProbeTimeout, DefaultKeepAliveProbeTimeout), MaxPerWindow: n,
	}
}

// BrowserContextStore names exactly one place a context's sealed versions are kept.
type BrowserContextStore struct {
	// S3 is a bucket billet reaches with its own signer.
	S3 *ObjectStoreS3 `yaml:"s3,omitempty"`
	// Directory is a directory on the control plane's own host, for one controller on a
	// SQLite ledger: a standby on another host could not read it.
	Directory string `yaml:"directory,omitempty"`
}

// ObjectStoreS3 is an S3 bucket, or an S3-compatible store, billet writes objects to.
type ObjectStoreS3 struct {
	// Bucket, Region, Prefix and Endpoint are as backup.s3's: Region is the signing
	// region, and with no Endpoint selects the AWS host; Prefix isolates a deployment
	// inside a shared bucket, and is what an IAM policy is scoped to.
	Bucket   string `yaml:"bucket"`
	Region   string `yaml:"region"`
	Prefix   string `yaml:"prefix,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty"`
	// KMSKeyID selects a customer-managed key for S3's own encryption at rest, beneath
	// billet's sealing; empty is SSE-S3.
	KMSKeyID string `yaml:"kms_key_id,omitempty"`
}

// DefaultBrowserContextsPrefix is the prefix a context store's bucket keeps versions
// under when it names none.
const DefaultBrowserContextsPrefix = "billet-browser-contexts"

// The bounds of a context's save.
const (
	DefaultBrowserSaveTimeout = 10 * time.Minute
	MinBrowserSaveTimeout     = time.Minute
)

// SaveTimeoutDuration is the save timeout in force.
func (b *BrowserContextsConfig) SaveTimeoutDuration() time.Duration {
	if b == nil {
		return DefaultBrowserSaveTimeout
	}

	return orDefault(b.SaveTimeout, DefaultBrowserSaveTimeout)
}

// ContextStoreS3 is the context store's bucket with its defaults applied, or nil when
// the store is not a bucket.
func (b *BrowserContextsConfig) ContextStoreS3() *ObjectStoreS3 {
	if b == nil || b.Store.S3 == nil {
		return nil
	}

	s := *b.Store.S3
	s.Bucket, s.Region = strings.TrimSpace(s.Bucket), strings.TrimSpace(s.Region)
	s.Prefix, s.Endpoint = strings.TrimSpace(s.Prefix), strings.TrimSpace(s.Endpoint)
	s.KMSKeyID = strings.TrimSpace(s.KMSKeyID)

	if s.Prefix == "" {
		s.Prefix = DefaultBrowserContextsPrefix
	}

	return &s
}

// CheckObjectStoreS3 checks a bucket billet writes objects to, where naming its block.
func CheckObjectStoreS3(where string, s ObjectStoreS3) []error {
	return checkS3Bucket(where, s.Bucket, s.Region, s.Prefix, s.Endpoint)
}

// validateBrowserContexts checks `server.browsers.contexts`.
func (c *Config) validateBrowserContexts() []error {
	if c.Server == nil || c.Server.Browsers == nil || c.Server.Browsers.Contexts == nil {
		return nil
	}

	b := c.Server.Browsers.Contexts
	store := b.Store

	var errs []error

	switch {
	case store.S3 == nil && store.Directory == "":
		errs = append(errs, errors.New("server.browsers.contexts.store names neither s3 nor directory; a "+
			"context's versions are kept in exactly one"))
	case store.S3 != nil && store.Directory != "":
		errs = append(errs, errors.New("server.browsers.contexts.store names both s3 and directory; a "+
			"context's versions are kept in exactly one"))
	case store.S3 != nil:
		errs = append(errs, CheckObjectStoreS3("server.browsers.contexts.store.s3", *b.ContextStoreS3())...)
	case !filepath.IsAbs(store.Directory) || filepath.Clean(store.Directory) != store.Directory:
		// A PATH IS REFUSED, NEVER NORMALISED: it is where every saved profile lands.
		errs = append(errs, fmt.Errorf("server.browsers.contexts.store.directory %q is not a clean absolute "+
			"path", store.Directory))
	case c.Server.LedgerBackend() == StatePostgres:
		// A DIRECTORY IS ONE HOST'S: a standby controller that takes over a PostgreSQL
		// ledger on another host would find every READY version the ledger names missing.
		errs = append(errs, errors.New("server.browsers.contexts.store.directory is one host's, and a "+
			"PostgreSQL ledger may be served by a controller on another; keep contexts in s3"))
	}

	errs = append(errs, validateKeepAlive(b.KeepAlive, c.Server.Browsers.Timeouts().Start)...)

	if b.SaveTimeout != "" {
		d, err := time.ParseDuration(b.SaveTimeout)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.browsers.contexts.save_timeout %q is not a Go duration such "+
				"as 10m", b.SaveTimeout))
		case d < MinBrowserSaveTimeout:
			errs = append(errs, fmt.Errorf("server.browsers.contexts.save_timeout %s is under %s, too short to "+
				"carry a saved profile", d, MinBrowserSaveTimeout))
		}
	}

	return errs
}

// validateKeepAlive checks `server.browsers.contexts.keep_alive`, its sessions started
// within start.
func validateKeepAlive(k *BrowserKeepAliveConfig, start time.Duration) []error {
	if k == nil {
		return nil
	}

	const where = "server.browsers.contexts.keep_alive."

	var errs []error

	for _, f := range []struct{ key, value string }{
		{"min_every", k.MinEvery}, {"max_every", k.MaxEvery}, {"window", k.Window}, {"lifetime", k.Lifetime},
		{"probe_timeout", k.ProbeTimeout},
	} {
		if _, err := time.ParseDuration(f.value); f.value != "" && err != nil {
			errs = append(errs, fmt.Errorf("%s%s %q is not a Go duration such as 6h", where, f.key, f.value))
		}
	}

	if len(errs) > 0 {
		return errs
	}

	s := k.Settings()

	switch {
	case s.MinEvery < MinKeepAliveEvery:
		errs = append(errs, fmt.Errorf("%smin_every %s is under %s: a keep-alive is a whole session", where,
			s.MinEvery, MinKeepAliveEvery))
	case s.MaxEvery < s.MinEvery:
		errs = append(errs, fmt.Errorf("%smax_every %s is under min_every %s", where, s.MaxEvery, s.MinEvery))
	}

	if s.Window < time.Minute || s.Window > MaxKeepAliveWindow {
		errs = append(errs, fmt.Errorf("%swindow %s is not a minute to %s", where, s.Window, MaxKeepAliveWindow))
	}

	if k.MaxPerWindow < 0 || s.MaxPerWindow > 100_000 {
		errs = append(errs, fmt.Errorf("%smax_per_window %d is not 1 to 100000", where, k.MaxPerWindow))
	}

	if s.ProbeTimeout < MinBrowserProbeTimeout || s.ProbeTimeout > MaxBrowserProbeTimeout {
		errs = append(errs, fmt.Errorf("%sprobe_timeout %s is not %s to %s", where, s.ProbeTimeout,
			MinBrowserProbeTimeout, MaxBrowserProbeTimeout))
	}

	// A SESSION LIVES LONG ENOUGH TO START AND BE PROBED, and no longer than an hour: its
	// lifetime counts from its recording and asks its release however its run went, so one
	// shorter than its start's bound and its probe's would end every run unasked.
	if least := start + 2*s.ProbeTimeout + time.Minute; s.Lifetime < least || s.Lifetime > time.Hour {
		errs = append(errs, fmt.Errorf("%slifetime %s is not from server.browsers.start_timeout, twice probe_timeout "+
			"and a minute (%s) to 1h", where, s.Lifetime, least))
	}

	return errs
}
