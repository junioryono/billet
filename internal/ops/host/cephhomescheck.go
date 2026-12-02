package host

import (
	"context"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/store/ceph"
)

// homesChecker is what checkCephHomes asks: the homes client, or a test's.
type homesChecker interface {
	Check(ctx context.Context) (ceph.HomesReport, error)
}

// checkCephHomes proves, on the control plane's host, what provisioning credential homes
// rests on (server.workspaces.homes.cephfs, #513, #1157): the ceph client, the
// provisioning identity's keyring, and the cluster's answers, failing the check on
// anything it could not prove.
//
// A PREFLIGHT'S CLIENT: it names no deployment (deploymentid.Preflight), because
// Check provisions nothing and names no home.
func checkCephHomes(ctx context.Context, env cli.Env, cfg config.CephFSHomesConfig) error {
	h, err := ceph.NewHomes(cfg, deploymentid.Preflight)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs: %w", err)
	}

	// THE KEYRING READABLE BY THIS ACCOUNT, said apart from the cluster's refusal: a
	// keyring the service account cannot read reads as an identity the cluster refused.
	if cfg.KeyringPath != "" {
		f, _, err := regularfile.Open(cfg.KeyringPath, regularfile.Options{})
		if err != nil {
			return fmt.Errorf("server.workspaces.homes.cephfs.keyring_path: the provisioning identity's keyring "+
				"cannot be read by this account: %w", err)
		}

		_ = f.Close()
	}

	return reportCephHomes(ctx, env, cfg, h)
}

// reportCephHomes prints what the check found, whether or not it passed: a pool's
// quota and the monitors a guest would reach are worth seeing either way.
func reportCephHomes(ctx context.Context, env cli.Env, cfg config.CephFSHomesConfig, h homesChecker) error {
	report, err := h.Check(ctx)

	fmt.Fprintf(env.Stdout, "homes    client.%s -> volume %s, group %s, %s each\n", cfg.User, report.FS,
		report.Group, cfg.Size)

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

	// WHICH MONITORS A HOME NAMES: each workspace node holds them to its own
	// node.ceph.homes.public_network, and refuses a home whose guest could not reach them.
	if len(report.Monitors) > 0 {
		fmt.Fprintf(env.Stdout, "         a home names monitors %v, which each workspace node's "+
			"node.ceph.homes.public_network must hold\n", report.Monitors)
	}

	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs: this control plane cannot prove a credential home would "+
			"be confined to its owner: %w", err)
	}

	return nil
}
