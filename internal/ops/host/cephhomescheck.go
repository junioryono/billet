package host

import (
	"context"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/store/ceph"
)

// homesChecker is what checkCephHomes asks: the homes client, or a test's.
type homesChecker interface {
	Check(ctx context.Context) (ceph.HomesReport, error)
}

// checkCephHomes proves what a node provisioning credential homes rests on
// (node.ceph.homes, #513) and fails the check on anything it could not prove.
//
// A PREFLIGHT'S CLIENT: it names no deployment (deploymentid.Preflight), because
// Check provisions nothing and names no home.
func checkCephHomes(ctx context.Context, env cli.Env, cfg *config.CephConfig) error {
	h, err := ceph.NewHomes(*cfg, deploymentid.Preflight)
	if err != nil {
		return fmt.Errorf("node.ceph.homes: %w", err)
	}

	return reportCephHomes(ctx, env, cfg, h)
}

// reportCephHomes prints what the check found, whether or not it passed: a pool's
// quota and the monitors a guest would reach are worth seeing either way.
func reportCephHomes(ctx context.Context, env cli.Env, cfg *config.CephConfig, h homesChecker) error {
	report, err := h.Check(ctx)

	fmt.Fprintf(env.Stdout, "homes    client.%s -> volume %s, group %s, %s each\n", cfg.Homes.User, report.FS,
		report.Group, cfg.Homes.Size)

	pools := slices.Sorted(func(yield func(string) bool) {
		for p := range report.PoolQuota {
			if !yield(p) {
				return
			}
		}
	})

	for _, p := range pools {
		quota := "NO QUOTA"
		if q := report.PoolQuota[p]; q > 0 {
			quota = "quota " + config.ByteSize(q).String()
		}

		fmt.Fprintf(env.Stdout, "         data pool %s: %s\n", p, quota)
	}

	if len(report.Monitors) > 0 {
		fmt.Fprintf(env.Stdout, "         a guest reaches monitors %v inside %v\n", report.Monitors,
			cfg.Homes.PublicNetwork)
	}

	if err != nil {
		return fmt.Errorf("node.ceph.homes: this node cannot prove a credential home would be confined to its "+
			"owner: %w", err)
	}

	return nil
}
