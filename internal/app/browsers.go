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
func newBrowserController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	steering []browserctl.Option,
) (*browserctl.Controller, error) {
	var block *config.BrowsersConfig
	if cfg.Server != nil {
		block = cfg.Server.Browsers
	}

	return browserctl.New(a, plane, block, slog.Default(), steering...)
}
