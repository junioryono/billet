package app

import (
	"context"
	"errors"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// The root pool's families (ADR-033).
const (
	familyRootPoolFill  = "billet_node_root_pool_fill_ratio"
	familyRootPoolState = "billet_node_root_pool_state"
)

var rootPoolFamilies = []metrics.Family{
	{Name: familyRootPoolFill, Labels: []string{"part"},
		Help: "How full this node's root pool is, as a fraction, of its data (part=data) and its metadata " +
			"(part=metadata). Past node.firecracker.root_pool.fill_limit_percent the node makes new root disks in the " +
			"site's store instead."},
	{Name: familyRootPoolState, Labels: []string{"state"},
		Help: "Whether this node's root pool is out_of_space (its guests' writes fail), read_only (its metadata " +
			"may not hold a change), needs_check (thin_check asked for) or failed (the kernel failed it, and its " +
			"fill is unknown), each 1 when it is."},
}

// poolStatus reads a pool's status without committing it, once its table proves it
// over the configured devices, or a volume the node records proves it the pool under
// that volume.
type poolStatus interface {
	Active(ctx context.Context) (bool, error)
	Observe(ctx context.Context) (thinpool.Status, error)
	HoldsARecordedVolume(ctx context.Context) (bool, error)
}

// recordedPool is the configured pool, with the registry under the node's state
// directory to prove it by.
type recordedPool struct {
	*thinpool.Pool
	dir string
}

// HoldsARecordedVolume says whether the pool holds a volume the registry records and
// has not discarded, by the volume's own table; a registry that cannot be read, or a
// table that cannot, is an error unless another volume proves it.
func (p recordedPool) HoldsARecordedVolume(ctx context.Context) (bool, error) {
	volumes, err := thinroot.Recorded(ctx, p.dir)
	if err != nil {
		return false, err
	}

	var failures []error

	for _, v := range volumes {
		if v.Discarded {
			continue
		}

		held, err := p.Holds(ctx, v.ID, v.Name)
		if held {
			return true, nil
		}

		if err != nil {
			failures = append(failures, err)
		}
	}

	return false, errors.Join(failures...)
}

// RootPoolMetrics is the node's root pool as gauges, read at every scrape. A node
// with no root pool reports none; a pool whose status cannot be read reports none
// of its families, so a scrape never shows an empty pool it did not see.
func (n *Node) RootPoolMetrics() MetricsSource {
	cfg := n.cfg

	return MetricsSource{
		name:     "rootpool",
		families: rootPoolFamilies,
		read:     rootPoolSnapshot(func() (poolStatus, bool, error) { return configuredRootPool(cfg, thinpool.Exec) }),
	}
}

// configuredRootPool is the pool cfg configures, run through run, with the node's
// registry under its state directory to prove it by; none when it configures none.
func configuredRootPool(cfg *config.Config, run thinpool.Runner) (poolStatus, bool, error) {
	if cfg.Node.Firecracker == nil || cfg.Node.Firecracker.RootPool == nil {
		return nil, false, nil
	}

	rp := cfg.Node.Firecracker.RootPool

	pool, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, run)
	if err != nil {
		return nil, true, err
	}

	return recordedPool{Pool: pool, dir: cfg.Node.StateDir}, true, nil
}

// rootPoolSnapshot reads the pool open answers, if there is one.
func rootPoolSnapshot(open func() (poolStatus, bool, error)) func(context.Context) (metrics.Snapshot, error) {
	return func(ctx context.Context) (metrics.Snapshot, error) {
		pool, ok, err := open()
		if err != nil || !ok {
			return metrics.Snapshot{}, err
		}

		// A POOL OF ITS NAME OVER OTHER DEVICES IS NOT THIS NODE'S, and its counters
		// are not reported as this node's; none active reports none. One whose
		// devices cannot be read (a dead drive's links are gone) is read only once a
		// volume the node records proves it the pool under that volume: its failure is
		// the state worth seeing, and a pool nothing proves is could not tell.
		active, err := pool.Active(ctx)
		if errors.Is(err, thinpool.ErrOtherDevices) {
			return nil, err
		}

		if err == nil && !active {
			return metrics.Snapshot{}, nil
		}

		if err != nil {
			held, holdsErr := pool.HoldsARecordedVolume(ctx)
			if holdsErr != nil || !held {
				return nil, errors.Join(err, holdsErr)
			}
		}

		status, err := pool.Observe(ctx)
		if err != nil {
			return nil, err
		}

		one := func(b bool) float64 {
			if b {
				return 1
			}

			return 0
		}

		snap := metrics.Snapshot{
			familyRootPoolState: {
				{Labels: []string{"out_of_space"}, Value: one(status.OutOfSpace)},
				{Labels: []string{"read_only"}, Value: one(status.ReadOnly)},
				{Labels: []string{"needs_check"}, Value: one(status.NeedsCheck)},
				{Labels: []string{"failed"}, Value: one(status.Failed)},
			},
		}

		// A FAILED POOL REPORTS NO COUNTERS, so its fill is unknown and absent,
		// never a fraction made from zeros.
		if !status.Failed {
			snap[familyRootPoolFill] = []metrics.Sample{
				{Labels: []string{"data"}, Value: status.DataFill()},
				{Labels: []string{"metadata"}, Value: status.MetadataFill()},
			}
		}

		return snap, nil
	}
}

// The root disks made in the site's store because the pool could not take them (#707).
const (
	familyRootDiskFallbacks     = "billet_node_root_disk_fallbacks"
	familyRootDiskFallbackSince = "billet_node_root_disk_fallback_since_seconds"
)

var rootDiskFallbackFamilies = []metrics.Family{
	{Name: familyRootDiskFallbacks, Labels: []string{"reason"},
		Help: "How many root disks this node has made in the site's store because its root pool could not take " +
			"them, since the last one the pool took, by the last reason given: unavailable (the pool could not be " +
			"proved and activated), full (past its fill limit, out of space, read-only, asking for a check, " +
			"failed, or with less free data than the root disk) or unreadable (its fill could not be read). " +
			"Absent while the pool takes every launch."},
	{Name: familyRootDiskFallbackSince,
		Help: "When the first of those root disks was made, in Unix seconds. Absent while the pool takes every launch."},
}

// RootDiskFallbackMetrics is the record of root disks made in the store as gauges,
// read at every scrape. A node with no root pool reports none, a record that cannot be
// read reports no family, and none is a pool that took every launch since it last did.
func (n *Node) RootDiskFallbackMetrics() MetricsSource {
	cfg := n.cfg

	return MetricsSource{
		name:     "rootdisk",
		families: rootDiskFallbackFamilies,
		read: func(context.Context) (metrics.Snapshot, error) {
			if cfg.Node.Firecracker == nil || cfg.Node.Firecracker.RootPool == nil {
				return metrics.Snapshot{}, nil
			}

			return rootDiskFallbackSnapshot(cfg.Node.StateDir)
		},
	}
}

// rootDiskFallbackSnapshot reads the record under dir.
func rootDiskFallbackSnapshot(dir string) (metrics.Snapshot, error) {
	f, ok, err := thinroot.ReadFallback(dir)
	if err != nil {
		return nil, err
	}

	if !ok {
		return metrics.Snapshot{}, nil
	}

	return metrics.Snapshot{
		familyRootDiskFallbacks:     {{Labels: []string{f.Reason}, Value: float64(f.Count)}},
		familyRootDiskFallbackSince: {{Value: float64(f.Since.Unix())}},
	}, nil
}
