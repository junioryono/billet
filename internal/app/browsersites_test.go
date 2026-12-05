package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR'S ALLOCATOR HOLDS A BROWSER GOLDEN TO THE SITES SESSIONS RUN AT, as the control
// plane's does: `billet workspaces goldens build --browser` builds over NewAllocator, so a
// deployment offering sessions at aws alone builds none on a node at home, and says which key
// refused it; at aws it builds one.
func TestTheOperatorsAllocatorBuildsBrowserGoldensOnlyWhereSessionsRun(t *testing.T) {
	t.Parallel()

	for site, placed := range map[string]bool{"home": false, "aws": true} {
		t.Run(site, func(t *testing.T) {
			t.Parallel()

			db, err := state.Open(t.Context(), ledgertest.Dir(t))
			if err != nil {
				t.Fatalf("state.Open: %v", err)
			}

			t.Cleanup(func() { _ = db.Close() })

			cfg := &config.Config{Server: &config.ServerConfig{MaxVCPU: 8, MaxMemory: 16 * config.GiB,
				Browsers: &config.BrowsersConfig{Sites: []string{"aws"}}}}

			a, err := NewAllocator(cfg, db)
			if err != nil {
				t.Fatalf("NewAllocator: %v", err)
			}

			if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
				Name: "n1", Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
				WireMax: nodeapi.Version, WireVersion: nodeapi.Version, Site: site, RunsWorkspaces: true,
				BuildsGoldens: true, GoldenStore: "ceph:fsid/pool", RunsBrowsers: true,
			}); err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			_, _, err = a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{Kind: workspace.GoldenBrowser,
				Image: "chrome@verified", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator"})

			switch {
			case placed && err != nil:
				t.Errorf("a browser golden on a node at %s = %v, want it built", site, err)
			case !placed && (!errors.Is(err, alloc.ErrNoCapacity) || !strings.Contains(err.Error(),
				"server.browsers.sites")):
				t.Errorf("a browser golden on a node at %s = %v, want no capacity naming server.browsers.sites", site,
					err)
			}
		})
	}
}
