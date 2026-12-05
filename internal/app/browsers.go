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

	// EVERY SESSION IS REFUSED THE OPERATOR'S DENY LIST, as every workspace is (#1469), and a
	// context's profiles are carried where server.browsers.contexts names a store (#1023),
	// both before the harness's own steering, which may replace them.
	opts := append([]browserctl.Option{browserctl.WithDeny(workspaceDeny(cfg))}, steering...)

	if contextsKept(cfg) {
		profiles, err := newBrowserProfiles(cfg, a, plane, deployment, nil)
		if err != nil {
			return nil, err
		}

		opts = append([]browserctl.Option{browserctl.WithDeny(workspaceDeny(cfg)), browserctl.WithProfiles(profiles)},
			steering...)
	}

	return browserctl.New(a, plane, block, slog.Default(), opts...)
}

// workspaceDeny is server.workspaces.network.egress.deny, none where it is not configured.
func workspaceDeny(cfg *config.Config) []string {
	if cfg.Server == nil || cfg.Server.Workspaces == nil || cfg.Server.Workspaces.Network == nil {
		return nil
	}

	return cfg.Server.Workspaces.Network.Deny
}
