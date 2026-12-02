package app

import (
	"log/slog"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
)

// newBrowserController is the controller's browser session controller (#1022), over the
// node wire this controller serves. It is built whether or not server.browsers is
// configured: a deployment that stopped configuring it still has sessions charged until
// each one's compute is proved gone, and only this settles them.
func newBrowserController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane, deployment string,
	steering []browserctl.Option,
) (*browserctl.Controller, error) {
	var block *config.BrowsersConfig
	if cfg.Server != nil {
		block = cfg.Server.Browsers
	}

	// A CONTEXT'S PROFILES ARE CARRIED WHERE server.browsers.contexts NAMES A STORE
	// (#1023), before the harness's own steering, which may replace them.
	opts := steering

	if contextsKept(cfg) {
		profiles, err := newBrowserProfiles(cfg, a, plane, deployment, nil)
		if err != nil {
			return nil, err
		}

		opts = append([]browserctl.Option{browserctl.WithProfiles(profiles)}, steering...)
	}

	return browserctl.New(a, plane, block, slog.Default(), opts...)
}
