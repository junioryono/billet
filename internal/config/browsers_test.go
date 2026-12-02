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
