package config

import (
	"strings"
	"testing"
	"time"
)

// browsersYAML is validConfig with a `server.browsers` block.
func browsersYAML(block string) string {
	indented := "  browsers:\n"
	for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		indented += "    " + line + "\n"
	}

	return strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+indented, 1)
}

const goodBrowsers = `golden_images: [chrome@verified]
max_vcpu: 4
max_memory: 8GiB
idle_timeout: 2m
max_idle_timeout: 20m
interactive_idle_timeout: 10m
max_interactive_idle_timeout: 1h
lifetime: 30m
max_lifetime: 4h
start_timeout: 90s
`

// A GOOD BLOCK LOADS AS WRITTEN, and its timeouts are the ones it names.
func TestAGoodBrowsersBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, browsersYAML(goodBrowsers)))
	if err != nil {
		t.Fatalf("a good browsers block was refused: %v", err)
	}

	b := cfg.Server.Browsers

	want := BrowserTimeouts{Idle: 2 * time.Minute, MaxIdle: 20 * time.Minute, InteractiveIdle: 10 * time.Minute,
		MaxInteractiveIdle: time.Hour, Lifetime: 30 * time.Minute, MaxLifetime: 4 * time.Hour, Start: 90 * time.Second}
	if b == nil || b.Timeouts() != want || !b.AllowsGoldenImage("chrome@verified") || b.AllowsGoldenImage("other") {
		t.Errorf("the block loaded as %+v, timeouts %+v", b, b.Timeouts())
	}

	if err := b.FitsGoldenShape(4, 8*GiB); err != nil {
		t.Errorf("a golden at the bounds is refused: %v", err)
	}

	if err := b.FitsGoldenShape(5, 8*GiB); err == nil {
		t.Error("a golden past max_vcpu is not refused")
	}
}

// A BLOCK THAT NAMES NOTHING HAS THE DEFAULTS, and no block builds no golden.
func TestAnEmptyBrowsersBlockHasTheDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, browsersYAML("golden_images: []\n")))
	if err != nil {
		t.Fatalf("an empty browsers block was refused: %v", err)
	}

	want := BrowserTimeouts{Idle: DefaultBrowserIdleTimeout, MaxIdle: DefaultBrowserMaxIdleTimeout,
		InteractiveIdle: DefaultBrowserInteractiveIdleTimeout, MaxInteractiveIdle: DefaultBrowserMaxInteractiveIdleTimeout,
		Lifetime: DefaultBrowserLifetime, MaxLifetime: DefaultBrowserMaxLifetime, Start: DefaultBrowserStartTimeout}
	if got := cfg.Server.Browsers.Timeouts(); got != want {
		t.Errorf("an empty block's timeouts are %+v, want %+v", got, want)
	}

	var none *BrowsersConfig
	if none.AllowsGoldenImage("chrome@verified") || none.FitsGoldenShape(1, GiB) == nil {
		t.Error("an absent block allows a golden")
	}

	if got := cfg.Server.Browsers.EffectiveViewBandwidth(); got != 4*MiB {
		t.Errorf("an empty block's view bandwidth is %s, want 4MiB", got)
	}
}

// A VIEW'S BANDWIDTH IS TAKEN AT EITHER BOUND, AS WRITTEN (#1026).
func TestAViewsBandwidthIsTakenWithinItsBounds(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]ByteSize{"256KiB": 256 * KiB, "64MiB": 64 * MiB, "1MiB": MiB} {
		cfg, err := Load(writeConfig(t, browsersYAML(goodBrowsers+"view_bandwidth: "+raw+"\n")))
		if err != nil {
			t.Fatalf("view_bandwidth %s was refused: %v", raw, err)
		}

		if got := cfg.Server.Browsers.EffectiveViewBandwidth(); got != want {
			t.Errorf("view_bandwidth %s is in force as %s", raw, got)
		}
	}
}

// WHAT A BLOCK CANNOT MEAN IS REFUSED, each by name.
func TestABrowsersBlockIsRefusedWhatItCannotMean(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		from, to, want string
	}{
		"a timeout that is not one": {"idle_timeout: 2m", "idle_timeout: soon", "idle_timeout \"soon\""},
		"a timeout too short":       {"start_timeout: 90s", "start_timeout: 5s", "start_timeout 5s is under"},
		"a default past its max":    {"lifetime: 30m", "lifetime: 5h", "lifetime 5h0m0s is more than max_lifetime"},
		"an idle default past its max": {"idle_timeout: 2m", "idle_timeout: 21m",
			"idle_timeout 21m0s is more than max_idle_timeout"},
		"an interactive default past its max": {"interactive_idle_timeout: 10m", "interactive_idle_timeout: 2h",
			"interactive_idle_timeout 2h0m0s is more than max_interactive_idle_timeout"},
		"an interactive timeout too short": {"max_interactive_idle_timeout: 1h", "max_interactive_idle_timeout: 10s",
			"max_interactive_idle_timeout 10s is under"},
		"a negative shape": {"max_vcpu: 4", "max_vcpu: -1", "max_vcpu must not be negative"},
		"an image twice":   {"[chrome@verified]", "[chrome@verified, chrome@verified]", "listed twice"},
		"a padded image":   {"[chrome@verified]", `[" chrome@verified"]`, "surrounding whitespace"},
		"an image too long for its scope": {"[chrome@verified]", "[" + strings.Repeat("i", MaxBrowserImage+1) + "]",
			"could not be recorded"},
		"a stray key": {"max_vcpu: 4", "max_vcpu: 4\nmax_sessions: 9", `field max_sessions not found`},
		"a view's bandwidth under the least": {"max_vcpu: 4", "max_vcpu: 4\nview_bandwidth: 255KiB",
			"view_bandwidth 255KiB is not from 256KiB to 64MiB"},
		"a view's bandwidth past the most": {"max_vcpu: 4", "max_vcpu: 4\nview_bandwidth: 65MiB",
			"view_bandwidth 65MiB is not from 256KiB to 64MiB"},
		"a zero view's bandwidth": {"max_vcpu: 4", "max_vcpu: 4\nview_bandwidth: 0",
			"view_bandwidth 0B is not from"},
		"a negative view's bandwidth": {"max_vcpu: 4", "max_vcpu: 4\nview_bandwidth: -1",
			"byte size \"-1\""},
	} {
		block := strings.Replace(goodBrowsers, tc.from, tc.to, 1)
		if block == goodBrowsers {
			t.Fatalf("%s: the case changed nothing", name)
		}

		_, err := Load(writeConfig(t, browsersYAML(block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

const goodContexts = `golden_images: [chrome@verified]
contexts:
  store:
    s3:
      bucket: billet-contexts
      region: us-west-2
  save_timeout: 5m
`

// A CONTEXT STORE LOADS AS WRITTEN, its bucket's prefix defaulted and its save timeout
// the one it names.
func TestAGoodBrowserContextsBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, browsersYAML(goodContexts)))
	if err != nil {
		t.Fatalf("a good contexts block was refused: %v", err)
	}

	c := cfg.Server.Browsers.Contexts

	s3 := c.ContextStoreS3()
	if s3 == nil || s3.Bucket != "billet-contexts" || s3.Prefix != DefaultBrowserContextsPrefix {
		t.Errorf("the store loaded as %+v", s3)
	}

	if got := c.SaveTimeoutDuration(); got != 5*time.Minute {
		t.Errorf("the save timeout is %s, want 5m", got)
	}

	var none *BrowserContextsConfig
	if none.SaveTimeoutDuration() != DefaultBrowserSaveTimeout || none.ContextStoreS3() != nil {
		t.Error("an absent block is not the defaults")
	}

	dir, err := Load(writeConfig(t, browsersYAML(strings.Replace(goodContexts,
		"    s3:\n      bucket: billet-contexts\n      region: us-west-2\n", "    directory: /var/lib/billet/contexts\n",
		1))))
	if err != nil {
		t.Fatalf("a directory store on a SQLite ledger was refused: %v", err)
	}

	if got := dir.Server.Browsers.Contexts.Store.Directory; got != "/var/lib/billet/contexts" {
		t.Errorf("the directory loaded as %q", got)
	}
}

// WHAT A CONTEXT STORE CANNOT MEAN IS REFUSED, each by name.
func TestABrowserContextsBlockIsRefusedWhatItCannotMean(t *testing.T) {
	t.Parallel()

	s3 := "    s3:\n      bucket: billet-contexts\n      region: us-west-2\n"

	for name, tc := range map[string]struct {
		from, to, want string
	}{
		"no store": {s3, "    {}\n", "names neither s3 nor directory"},
		"two stores": {s3, s3 + "    directory: /var/lib/billet/contexts\n",
			"names both s3 and directory"},
		"a relative directory": {s3, "    directory: contexts\n", "is not a clean absolute path"},
		"an unclean directory": {s3, "    directory: /var/lib/../contexts\n", "is not a clean absolute path"},
		"a bucket with a dot":  {"bucket: billet-contexts", "bucket: billet.contexts", "store.s3.bucket"},
		"a wildcard prefix": {"region: us-west-2", "region: us-west-2\n      prefix: contexts/*",
			"store.s3.prefix must be a relative object prefix"},
		"a region that is none": {"region: us-west-2", "region: west", "store.s3.region is required"},
		"a region billet derives no endpoint for": {"region: us-west-2", "region: us-iso-east-1",
			"derives no endpoint for; name its endpoint"},
		"a save timeout that is not one": {"save_timeout: 5m", "save_timeout: soon",
			`save_timeout "soon" is not a Go duration`},
		"a save timeout too short": {"save_timeout: 5m", "save_timeout: 10s", "save_timeout 10s is under 1m0s"},
		"a stray key":              {"save_timeout: 5m", "save_timeout: 5m\n  retain: 3", "field retain not found"},
	} {
		block := strings.Replace(goodContexts, tc.from, tc.to, 1)
		if block == goodContexts {
			t.Fatalf("%s: the case changed nothing", name)
		}

		_, err := Load(writeConfig(t, browsersYAML(block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

// A DIRECTORY IS ONE HOST'S, and a PostgreSQL ledger may be served from another: a
// directory store is refused there, and a bucket is not.
func TestADirectoryContextStoreIsRefusedOnAPostgresLedger(t *testing.T) {
	t.Parallel()

	block := "  browsers:\n    golden_images: [chrome@verified]\n    contexts:\n      store:\n"

	_, err := loadServer(t, postgresServer(t, block+"        directory: /var/lib/billet/contexts\n"))
	if err == nil || !strings.Contains(err.Error(), "keep contexts in s3") {
		t.Errorf("a directory store on a PostgreSQL ledger: %v, want a refusal", err)
	}

	if _, err := loadServer(t, postgresServer(t, block+
		"        s3:\n          bucket: billet-contexts\n          region: us-west-2\n")); err != nil {
		t.Errorf("a bucket on a PostgreSQL ledger was refused: %v", err)
	}
}

// A REGION BILLET DERIVES NO ENDPOINT FOR IS TAKEN WITH ONE NAMED FOR IT.
func TestABucketInARegionBilletKnowsNoEndpointOfTakesANamedOne(t *testing.T) {
	t.Parallel()

	block := strings.Replace(goodContexts, "region: us-west-2",
		"region: us-iso-east-1\n      endpoint: https://s3.objects.example.internal", 1)

	if _, err := Load(writeConfig(t, browsersYAML(block))); err != nil {
		t.Errorf("a bucket in us-iso-east-1 behind a named endpoint: %v, want it taken", err)
	}
}

// browsersAtSites is validConfig declaring home and aws, its browsers block's sites as written.
func browsersAtSites(sites string) string {
	return browsersYAML(goodBrowsers+sites) + "\nsites:\n  - name: home\n    store: ceph\n  - name: aws\n    store: ceph\n"
}

// A SESSION RUNS AT THE SITES server.browsers.sites NAMES, each a declared site, once: absent is
// every site; a list naming none, a site never declared, one named twice and one padded are
// refused, each naming what it refuses.
func TestBrowserSitesAreDeclaredSites(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, browsersAtSites("sites: [aws]\n")))
	if err != nil {
		t.Fatalf("a browsers block naming a declared site was refused: %v", err)
	}

	// A LIST NAMING NO SITE, which validation refuses, still offers no unsited host.
	if (&BrowsersConfig{Sites: []string{"aws", ""}}).OffersSite("") {
		t.Error("a list naming no site offers a host that names none")
	}

	b := cfg.Server.Browsers
	if !b.OffersSite("aws") || b.OffersSite("home") || b.OffersSite("") {
		t.Errorf("sessions at aws alone offer aws %t, home %t, no site %t", b.OffersSite("aws"), b.OffersSite("home"),
			b.OffersSite(""))
	}

	cfg, err = Load(writeConfig(t, browsersAtSites("")))
	if err != nil {
		t.Fatalf("a browsers block naming no sites was refused: %v", err)
	}

	if b := cfg.Server.Browsers; !b.OffersSite("home") || !b.OffersSite("aws") || !b.OffersSite("") {
		t.Error("a browsers block naming no sites does not offer every site")
	}

	for name, c := range map[string]struct{ sites, says string }{
		"an empty list":         {"sites: []\n", "names no site"},
		"an undeclared site":    {"sites: [elsewhere]\n", `"elsewhere", which is not a declared site`},
		"a site named twice":    {"sites: [aws, aws]\n", "names twice"},
		"a padded site":         {"sites: [\" aws\"]\n", "leading or trailing whitespace"},
		"an empty entry":        {"sites: [aws, \"\"]\n", "server.browsers.sites[1] names no site"},
		"a stray dash":          {"sites:\n  - aws\n  -\n", "server.browsers.sites[1] names no site"},
		"a key with no list":    {"sites:\n", "must be a list of declared sites"},
		"a null":                {"sites: ~\n", "must be a list of declared sites"},
		"every entry commented": {"sites:\n  # - aws\n", "must be a list of declared sites"},
		"no sites block at all": {"sites: [aws]\n", "declares no sites"},
	} {
		body := browsersAtSites(c.sites)
		if name == "no sites block at all" {
			body = browsersYAML(goodBrowsers + c.sites)
		}

		_, err := Load(writeConfig(t, body))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: Load = %v, want it refused saying %q", name, err, c.says)
		}
	}
}
