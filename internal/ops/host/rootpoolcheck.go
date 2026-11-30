package host

import (
	"context"
	"fmt"
	"os"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/thinpool"
)

// checkRootPool says what the node's start will find of its root pool (ADR-033):
// that its drive is proved its own, whether the pool is active, how full it is
// against its limit, and what state it is in. A node without a root pool prints
// nothing here.
//
// THE PROOF NEEDS ROOT, to open the drive, so a check run as another user says it
// could not tell rather than calling the drive fine; run as root, a drive the proof
// refuses fails the check, as it refuses the node's start.
func checkRootPool(ctx context.Context, env cli.Env, cfg *config.Config, run thinpool.Runner, root bool) error {
	if cfg.Node.Firecracker == nil || cfg.Node.Firecracker.RootPool == nil {
		return nil
	}

	rp := cfg.Node.Firecracker.RootPool

	configured, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
	if err != nil {
		return err
	}

	if !root {
		fmt.Fprintf(env.Stdout, "rootpool whether %s and %s are a drive of their own cannot be told without root; "+
			"run billet check as root\n", rp.Metadata, rp.Data)

		return nil
	}

	proved, err := thinpool.ProveDedicated(ctx, run, configured)
	if err != nil {
		return fmt.Errorf("node.firecracker.root_pool is not on a drive of its own, so the node will not start: %w", err)
	}

	pool, err := thinpool.New(thinpool.PoolName, proved.Metadata, proved.Data, run)
	if err != nil {
		return err
	}

	active, err := pool.Active(ctx)
	if err != nil {
		return err
	}

	if !active {
		has, err := pool.HasPool(ctx)
		if err != nil {
			return err
		}

		if !has {
			return fmt.Errorf("node.firecracker.root_pool's metadata %s holds no pool; make one with "+
				"`billet node thin-pool init`", proved.Metadata)
		}

		fmt.Fprintf(env.Stdout, "rootpool %s and %s hold a pool, proved a drive of their own; the node activates "+
			"it at its start\n", proved.Metadata, proved.Data)

		return nil
	}

	status, err := pool.Status(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "rootpool %s active on %s and %s, proved a drive of their own: data %.0f%%, metadata "+
		"%.0f%% full against a launch limit of %d%%\n", thinpool.PoolName, proved.Metadata, proved.Data,
		100*status.DataFill(), 100*status.MetadataFill(), rp.FillLimitPercent)

	if status.OutOfSpace || status.ReadOnly || status.NeedsCheck {
		return fmt.Errorf("the root pool is out of space %v, read-only %v, needs a check %v, so no guest can be "+
			"launched on it", status.OutOfSpace, status.ReadOnly, status.NeedsCheck)
	}

	return nil
}

// isRoot reports whether billet check runs as root.
func isRoot() bool { return os.Geteuid() == 0 }
