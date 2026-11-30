package app

import (
	"context"

	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/thinpool"
)

// The root pool's families (ADR-033).
const (
	familyRootPoolFill  = "billet_node_root_pool_fill_ratio"
	familyRootPoolState = "billet_node_root_pool_state"
)

var rootPoolFamilies = []metrics.Family{
	{Name: familyRootPoolFill, Labels: []string{"part"},
		Help: "How full this node's root pool is, as a fraction, of its data (part=data) and its metadata " +
			"(part=metadata). The node refuses new launches past node.firecracker.root_pool.fill_limit_percent."},
	{Name: familyRootPoolState, Labels: []string{"state"},
		Help: "Whether this node's root pool is out_of_space (its guests' writes fail), read_only (its metadata " +
			"may not hold a change), needs_check (thin_check asked for) or failed (the kernel failed it, and its " +
			"fill is unknown), each 1 when it is."},
}

// poolStatus reads a pool's status without committing it.
type poolStatus interface {
	Observe(ctx context.Context) (thinpool.Status, error)
}

// RootPoolMetrics is the node's root pool as gauges, read at every scrape. A node
// with no root pool reports none; a pool whose status cannot be read reports none
// of its families, so a scrape never shows an empty pool it did not see.
func (n *Node) RootPoolMetrics() MetricsSource {
	cfg := n.cfg

	return MetricsSource{
		name:     "rootpool",
		families: rootPoolFamilies,
		read: rootPoolSnapshot(func() (poolStatus, bool, error) {
			if cfg.Node.Firecracker == nil || cfg.Node.Firecracker.RootPool == nil {
				return nil, false, nil
			}

			rp := cfg.Node.Firecracker.RootPool
			pool, err := thinpool.New(thinpool.PoolName, rp.Metadata, rp.Data, thinpool.Exec)

			return pool, true, err
		}),
	}
}

// rootPoolSnapshot reads the pool open answers, if there is one.
func rootPoolSnapshot(open func() (poolStatus, bool, error)) func(context.Context) (metrics.Snapshot, error) {
	return func(ctx context.Context) (metrics.Snapshot, error) {
		pool, ok, err := open()
		if err != nil || !ok {
			return metrics.Snapshot{}, err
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
