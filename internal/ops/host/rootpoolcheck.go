package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// rootPoolOps is what the root pool's check asks of the host; a test stands answers
// in.
type rootPoolOps struct {
	prove   func(context.Context, thinpool.Runner, *thinpool.Pool) (thinpool.Proved, error)
	active  func(*thinpool.Pool, context.Context) (bool, error)
	hasPool func(*thinpool.Pool, context.Context) (bool, error)
	observe func(*thinpool.Pool, context.Context) (thinpool.Status, error)
}

// hostRootPoolOps asks the host itself. Its reads commit nothing: the status is read
// with --noflush (Observe), and neither activation nor formatting is ever asked.
var hostRootPoolOps = rootPoolOps{
	prove:   thinpool.ProveDedicated,
	active:  (*thinpool.Pool).Active,
	hasPool: (*thinpool.Pool).HasPool,
	observe: (*thinpool.Pool).Observe,
}

// checkRootPool says what the node's start will find of its root pool (ADR-033):
// that its drive is proved its own, whether the pool is active, how full it is
// against its limit, and what state it is in. A node without a root pool prints
// nothing here.
//
// THE PROOF NEEDS ROOT, to open the drive, so a check run as another user says it
// could not tell rather than calling the drive fine; run as root, a drive the proof
// refuses fails the check, since the node then starts without its pool and makes
// every root disk in the site's store (#707).
func checkRootPool(ctx context.Context, env cli.Env, cfg *config.Config, run thinpool.Runner, root bool,
	ops rootPoolOps,
) error {
	if cfg.Node.Firecracker == nil {
		return nil
	}

	// DISCARDED VOLUMES WAITING ON A POOL THE NODE NO LONGER CONFIGURES are said too:
	// nothing purges them, and each keeps its origin, and its generation, in the store.
	if cfg.Node.Firecracker.RootPool == nil {
		reportWaitingDiscards(ctx, env, cfg.Node.StateDir, false)

		return nil
	}

	rp := cfg.Node.Firecracker.RootPool

	configured, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
	if err != nil {
		return err
	}

	// THE ROOT DISKS THE POOL DID NOT TAKE, AND THE VOLUMES WAITING ON IT, said whatever
	// the pool's state below and whoever runs the check (#707).
	reportRootDiskFallback(ctx, env, cfg.Node.StateDir)

	if !root {
		fmt.Fprintf(env.Stdout, "rootpool whether %s and %s are a drive of their own cannot be told without root; "+
			"run billet check as root\n", rp.Metadata, rp.Data)

		return nil
	}

	proved, err := ops.prove(ctx, run, configured)
	if err != nil {
		return fmt.Errorf("node.firecracker.root_pool is not on a drive of its own, so the node makes its root disks "+
			"in the site's store until it is: %w", err)
	}

	// THE PROVED DEVICES, by kernel path, as the node's start uses them.
	pool, err := thinpool.New(thinpool.PoolName, proved.Metadata, proved.Data, run)
	if err != nil {
		return err
	}

	active, err := ops.active(pool, ctx)
	if err != nil {
		return err
	}

	if !active {
		has, err := ops.hasPool(pool, ctx)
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

	status, err := ops.observe(pool, ctx)
	if err != nil {
		return err
	}

	// A FAILED POOL REPORTS NO COUNTERS: its fill is unknown, never shown as full.
	fill := fmt.Sprintf("data %.0f%%, metadata %.0f%% full against a launch limit of %d%%",
		100*status.DataFill(), 100*status.MetadataFill(), rp.FillLimitPercent)
	if status.Failed {
		fill = "failed by the kernel, its fill unknown"
	}

	fmt.Fprintf(env.Stdout, "rootpool %s active on %s and %s, proved a drive of their own: %s\n",
		thinpool.PoolName, proved.Metadata, proved.Data, fill)

	if status.Failed || status.OutOfSpace || status.ReadOnly || status.NeedsCheck {
		return fmt.Errorf("the root pool is failed %v, out of space %v, read-only %v, needs a check %v, so no "+
			"guest can be launched on it", status.Failed, status.OutOfSpace, status.ReadOnly, status.NeedsCheck)
	}

	return nil
}

// reportRootDiskFallback says how many root disks were made in the site's store because
// the pool could not take them, since it last took one, and why: a warning, since the
// node keeps its capacity meanwhile and its OSDs take those writes again; and how many
// discarded volumes wait for the pool to remove them, each keeping its origin, and its
// generation, in the store. A record that cannot be read is said so, never as none.
func reportRootDiskFallback(ctx context.Context, env cli.Env, stateDir string) {
	reportWaitingDiscards(ctx, env, stateDir, true)

	f, ok, err := thinroot.ReadFallback(stateDir)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "rootpool whether root disks are being made in the site's store cannot be told: %v\n", err)
	case ok:
		fmt.Fprintf(env.Stdout, "rootpool WARNING: %d root disk(s) made in the site's store since %s, because the pool "+
			"was %s (the last at %s); the pool takes the next it can\n", f.Count, f.Since.Format(time.RFC3339),
			f.Reason, f.Last.Format(time.RFC3339))
	}
}

// reportWaitingDiscards says how many volumes the registry under stateDir holds, read
// under the volumes' lock: on a node with its pool, the purge's backlog of discarded
// ones; on one without, a warning for every volume, discarded or not, since nothing
// removes any until the pool is configured again. A registry that cannot be read is
// said so, never as none.
func reportWaitingDiscards(ctx context.Context, env cli.Env, stateDir string, configured bool) {
	waiting, live, err := thinroot.Waiting(ctx, stateDir)

	// A NODE WITHOUT A POOL WHOSE STATE DIRECTORY IS NOT MADE YET recorded nothing there:
	// only the directory's own entry positively absent in a parent that resolves, never
	// a link to nothing or a path through one.
	// THE PARENT AS SPELLED, never cleaned: a path through a link and back by .. is not
	// its cleaned parent, and its final entry is a name, not . or ..
	if !configured && errors.Is(err, fs.ErrNotExist) {
		cut := strings.LastIndexByte(stateDir, '/')
		parentPath, base := stateDir[:cut+1], stateDir[cut+1:]

		_, lstatErr := os.Lstat(stateDir)
		parent, parentErr := os.Stat(parentPath)

		// A PATH THROUGH .. IS ONE ONLY WHERE ITS PARENT AS THE KERNEL RESOLVES IT IS THE
		// PARENT THE REGISTRY'S READER JOINS LEXICALLY: through a link they can be two.
		through := slices.Contains(strings.Split(stateDir, "/"), "..")
		if through {
			cleaned, cleanedErr := os.Stat(filepath.Dir(filepath.Clean(stateDir)))
			through = cleanedErr != nil || parentErr != nil || !os.SameFile(parent, cleaned)
		}

		if cut >= 0 && base != "" && base != "." && !through && errors.Is(lstatErr, fs.ErrNotExist) &&
			parentErr == nil && parent.IsDir() {
			return
		}
	}

	if err != nil {
		fmt.Fprintf(env.Stdout, "rootpool how many discarded root disks wait on the pool cannot be told: %v\n", err)

		return
	}

	switch {
	case configured:
		fmt.Fprintf(env.Stdout, "rootpool %d root disk(s) recorded on the pool, %d of them discarded and waiting "+
			"for the node's purge\n", waiting+live, waiting)
	case !configured && waiting+live > 0:
		fmt.Fprintf(env.Stdout, "rootpool WARNING: %d root disk(s), %d of them discarded, are recorded on a "+
			"root pool this node no longer configures; nothing removes them, and their origins stay in the "+
			"site's store, until node.firecracker.root_pool names the pool again\n", waiting+live, waiting)
	}
}

// isRoot reports whether billet check runs as root.
func isRoot() bool { return os.Geteuid() == 0 }
