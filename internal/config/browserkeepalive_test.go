package config

import (
	"strings"
	"testing"
	"time"
)

const goodKeepAlive = goodContexts + `  keep_alive:
    min_every: 2h
    max_every: 168h
    window: 30m
    max_per_window: 20
    lifetime: 10m
    probe_timeout: 45s
`

// A KEEP-ALIVE LOADS AS WRITTEN (#1032), and an empty block, or none, is the defaults.
func TestAGoodKeepAliveBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, browsersYAML(goodKeepAlive)))
	if err != nil {
		t.Fatalf("a good keep-alive block was refused: %v", err)
	}

	want := KeepAliveSettings{MinEvery: 2 * time.Hour, MaxEvery: 168 * time.Hour, Window: 30 * time.Minute,
		Lifetime: 10 * time.Minute, ProbeTimeout: 45 * time.Second, MaxPerWindow: 20}
	if got := cfg.Server.Browsers.Contexts.KeepAlive.Settings(); got != want {
		t.Errorf("the keep-alive loaded as %+v, want %+v", got, want)
	}

	empty, err := Load(writeConfig(t, browsersYAML(goodContexts+"  keep_alive: {}\n")))
	if err != nil {
		t.Fatalf("an empty keep-alive block was refused: %v", err)
	}

	defaults := KeepAliveSettings{MinEvery: DefaultKeepAliveMinEvery, MaxEvery: DefaultKeepAliveMaxEvery,
		Window: DefaultKeepAliveWindow, Lifetime: DefaultKeepAliveLifetime, ProbeTimeout: DefaultKeepAliveProbeTimeout,
		MaxPerWindow: DefaultKeepAliveMaxPerWindow}

	if got := empty.Server.Browsers.Contexts.KeepAlive; got == nil || got.Settings() != defaults {
		t.Errorf("an empty keep-alive block loaded as %+v, want the defaults", got)
	}

	var none *BrowserKeepAliveConfig
	if none.Settings() != defaults {
		t.Error("an absent keep-alive block is not the defaults")
	}
}

// WHAT A KEEP-ALIVE CANNOT MEAN IS REFUSED, each by name.
func TestAKeepAliveBlockIsRefusedWhatItCannotMean(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		from, to, want string
	}{
		"an interval that is not one":   {"min_every: 2h", "min_every: daily", `min_every "daily" is not a Go duration`},
		"an interval under the floor":   {"min_every: 2h", "min_every: 30m", "min_every 30m0s is under 1h0m0s"},
		"a ceiling under the floor":     {"max_every: 168h", "max_every: 1h", "max_every 1h0m0s is under min_every"},
		"a window under a minute":       {"window: 30m", "window: 10s", "window 10s is not a minute to 24h0m0s"},
		"a window past a day":           {"window: 30m", "window: 48h", "window 48h0m0s is not a minute"},
		"a cap below one":               {"max_per_window: 20", "max_per_window: -1", "max_per_window -1 is not 1"},
		"a cap past its bound":          {"max_per_window: 20", "max_per_window: 200000", "max_per_window 200000"},
		"a probe past the engine's":     {"probe_timeout: 45s", "probe_timeout: 3m", "probe_timeout 3m0s is not 10s"},
		"a probe too short to settle":   {"probe_timeout: 45s", "probe_timeout: 5s", "probe_timeout 5s is not 10s"},
		"a lifetime too short to probe": {"lifetime: 10m", "lifetime: 5m", "lifetime 5m0s is not from server.browsers.start_timeout"},
		"a lifetime past an hour":       {"lifetime: 10m", "lifetime: 2h", "lifetime 2h0m0s is not from"},
		"a stray key":                   {"lifetime: 10m", "lifetime: 10m\n    every: 6h", "field every not found"},
	} {
		block := strings.Replace(goodKeepAlive, tc.from, tc.to, 1)
		if block == goodKeepAlive {
			t.Fatalf("%s: the case changed nothing", name)
		}

		_, err := Load(writeConfig(t, browsersYAML(block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}
