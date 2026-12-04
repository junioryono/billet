package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// A NODE MOVED TO A ROOT POOL STILL REMOVES THE GENERATIONS ITS EARLIER CAPTURES NAMED
// (#1267): a builder's clone made before the move is discarded through its store, and so
// is what its capture left on it. Without this, every such builder's teardown would keep
// its jail, safely and for ever.
var _ firecracker.CaptureGenerations = (*thinroot.Disk)(nil)

// AND NAMES THE STORE EACH ROOT DISK IS KEPT IN (#1285): a jail records it before its clone,
// and a teardown discards only there. Without this a node on a root pool records nothing,
// and a store configured since is discarded in as before.
var _ firecracker.RootStores = (*thinroot.Disk)(nil)

// rootPoolOpenTimeout bounds a node's start on its root pool: the drive's proof, the
// pool's activation and the reclaim of origins no volume reads, each under its own
// command bounds.
const rootPoolOpenTimeout = 5 * time.Minute

// nodeProvider is the provider a node runs: NewProvider's, except that a Firecracker
// node with node.firecracker.root_pool boots its guests from that pool (ADR-033).
//
// NOT NewProvider: `billet images` builds its probes' provider through that, and its
// probes keep RBD clones, so nothing but the node makes or reclaims volumes in the
// node's pool.
func nodeProvider(ctx context.Context, cfg *config.Config, deployment string) (provider.Provider, error) {
	// EVERY JAIL UNDER THE BASE IT NAMES, whichever disk it boots from (#1085).
	if cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.Firecracker != nil {
		// AND THE NAME THEY RUN AS, which the ledger charges them to (#1081): asked first,
		// so a refusal records no base either.
		if err := checkJailName(cfg.Node.StateDir, cfg.Node.Firecracker.ChrootBase, deployment,
			cfg.Node.Name); err != nil {
			return nil, err
		}

		if err := holdJailRoot(cfg.Node.StateDir, cfg.Node.Firecracker.ChrootBase, deployment); err != nil {
			return nil, err
		}
	}

	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil ||
		cfg.Node.Firecracker.RootPool == nil {
		return NewProvider(cfg, deployment)
	}

	if cfg.Node.Ceph == nil {
		return nil, errors.New("billet: node.ceph is missing; a root pool's origins are clones of golden " +
			"images in the site's cluster")
	}

	store, err := ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, rootPoolOpenTimeout)
	defer cancel()

	disk, err := openRootPool(ctx, cfg, deployment, store, thinpool.Exec)
	if err != nil {
		return nil, err
	}

	return firecracker.New(deployment, *cfg.Node.Firecracker, disk, FirecrackerOptions(cfg)...)
}

// openRootPool proves the pool's drive is its alone, activates the pool (never
// making one: that is `billet node thin-pool init`'s), and answers the root disk
// over it, its unread origins reclaimed. A reclaim that fails is said and does not
// stop the node, since an origin left behind costs pool space, not correctness.
func openRootPool(
	ctx context.Context, cfg *config.Config, deployment string, store thinroot.Store, run thinpool.Runner,
) (*thinroot.Disk, error) {
	rp := cfg.Node.Firecracker.RootPool

	configured, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
	if err != nil {
		return nil, err
	}

	proved, err := thinpool.ProveDedicated(ctx, run, configured)
	if err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool is not on a drive of its own: %w", err)
	}

	// THE POOL IS ACTIVATED ON THE DEVICES PROVED, by kernel path, never on the
	// configured links again, which udev could reassign meanwhile; and proved once
	// more once it holds them, the same attachment of the same drive.
	pool, err := thinpool.New(thinpool.PoolName, proved.Metadata, proved.Data, run)
	if err != nil {
		return nil, err
	}

	if err := pool.Activate(ctx); err != nil {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool: %w", err)
	}

	if again, err := thinpool.ProveDedicated(ctx, run, pool); err != nil || again != proved {
		return nil, fmt.Errorf("billet: node.firecracker.root_pool changed while it was activated (%+v, then %+v): %w",
			proved, again, err)
	}

	disk, err := thinroot.New(slog.Default(), store, pool, cfg.Node.StateDir,
		ceph.OriginPrefixFor(deployment, cfg.Node.Name), rp.FillLimitPercent)
	if err != nil {
		return nil, err
	}

	reclaimed, err := disk.Reclaim(ctx)
	if err != nil {
		slog.Default().Warn("could not reclaim every root pool origin no volume reads; the next start will try "+
			"again", "error", err)
	}

	if n := len(reclaimed.Unread) + len(reclaimed.Unrecorded); n > 0 {
		slog.Default().Info("reclaimed root pool origins no volume reads", "unread", reclaimed.Unread,
			"unrecorded", reclaimed.Unrecorded)
	}

	return disk, nil
}
