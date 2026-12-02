package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/app"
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
	if errs := config.CheckCephFSHomes(cfg, ""); len(errs) > 0 {
		return fmt.Errorf("server.workspaces.homes.cephfs: %w", errors.Join(errs...))
	}

	// THE ceph.conf THE CONTROL PLANE READS AT ITS START, by its rule and as it copies it
	// (app.PinnedHomesConf): conf_path, or /etc/ceph/ceph.conf, never the client's own search
	// path, so what this check asks is the cluster the controller will, through one snapshot.
	pinned, remove, err := app.PinnedHomesConf(cfg.ConfPath)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.cephfs.conf_path: the homes cluster's ceph.conf cannot be read "+
			"by this account as the control plane reads it at its start: %w", err)
	}

	defer remove()

	cfg.ConfPath = pinned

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

// owedHomeKeys is what reportOwedHomeKeys asks: the allocator, or a test's.
type owedHomeKeys interface {
	OwedComputeHomes(ctx context.Context) (int64, error)
}

// reportOwedHomeKeys says how many cephfs home keys the ledger holds owed their revocation
// (#1214), whatever the backend now: a key is owed from before it is made until its
// compute is proved gone and the control plane proved it revoked, so a count that stays up
// while no workspace runs is a key held for a store this control plane no longer reaches.
// ADVISORY: it fails nothing, and a ledger it cannot read is said.
func reportOwedHomeKeys(ctx context.Context, env cli.Env, a owedHomeKeys) {
	n, err := a.OwedComputeHomes(ctx)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "homes    could not read the home keys owed their revocation from the ledger: %v\n", err)
	case n > 0:
		fmt.Fprintf(env.Stdout, "homes    %d home keys owed their revocation: each is revoked once its compute is "+
			"proved gone, and one held longer is said in the controller's log\n", n)
	}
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
