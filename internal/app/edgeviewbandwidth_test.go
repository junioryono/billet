package app

import (
	"log/slog"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
)

// THE EDGE PACES EACH LIVE VIEW TO THE CONFIGURED BUDGET (#1026), or to the default
// where none is configured; an edge that serves no browser sessions is given no views.
func TestTheEdgePacesViewsToTheConfiguredBandwidth(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	log := slog.New(slog.DiscardHandler)

	served := func(b *config.BrowsersConfig) *config.Config {
		return &config.Config{Server: &config.ServerConfig{
			Edge:     &config.EdgeConfig{Applications: &config.EdgeApplicationsConfig{}},
			Browsers: b,
		}}
	}

	configured := config.ByteSize(1 << 20)

	for name, tc := range map[string]struct {
		cfg  *config.Config
		want int64
	}{
		"a configured budget": {cfg: served(&config.BrowsersConfig{ViewBandwidth: &configured}), want: 1 << 20},
		"no budget configured": {cfg: served(&config.BrowsersConfig{}),
			want: int64(config.DefaultViewBandwidth)},
	} {
		var opts edge.Options
		if edgeBrowserOptions(&opts, tc.cfg, a, nil, log) == nil || opts.Views == nil {
			t.Fatalf("%s: the edge was given no live views", name)
		}

		if opts.ViewBandwidth != tc.want {
			t.Errorf("%s: views paced to %d bytes a second, want %d", name, opts.ViewBandwidth, tc.want)
		}
	}

	var none edge.Options
	if edgeBrowserOptions(&none, served(nil), a, nil, log) != nil || none.Views != nil || none.ViewBandwidth != 0 {
		t.Error("an edge serving no browser sessions was given live views")
	}

	// AN EDGE TAKING NO APPLICATION'S KEY, browsers configured or not, is given none.
	noKeys := served(&config.BrowsersConfig{})
	noKeys.Server.Edge.Applications = nil

	var keyless edge.Options
	if edgeBrowserOptions(&keyless, noKeys, a, nil, log) != nil || keyless.Views != nil {
		t.Error("an edge taking no application's key was given live views")
	}
}
