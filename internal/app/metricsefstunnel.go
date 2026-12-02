package app

import (
	"context"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
)

// familyEFSHomeTunnel is each EFS node's tunnel to the homes as its last probe answered
// (#1184), judged by JudgeEFSTunnel as billet check judges it.
const familyEFSHomeTunnel = "billet_efs_home_tunnel"

var efsTunnelFamily = metrics.Family{Name: familyEFSHomeTunnel, Labels: []string{"node", "state"},
	Help: "Each node that runs workspaces, by its EFS tunnel's last probe: reached and not_reached count the " +
		"mount targets its current process last reached over TLS or did not, and unchecked is 1 for a node " +
		"whose tunnel could not be told (no answer since it registered, one older than 30 minutes or of " +
		"another file system, or an older wire), with both counts 0. It counts the mount targets the controller " +
		"last asked, so one EFS lists since shows only once the next probe asks it; billet check also holds " +
		"the answer to the targets EFS lists now. Reached over TLS is not a credential proved. Absent where " +
		"homes are not on EFS."}

// efsTunnelStates are the family's closed set of states.
var efsTunnelStates = []string{"reached", "not_reached", "unchecked"}

// efsTunnelLedger is what the gauge reads: the allocator, or a test's.
type efsTunnelLedger interface {
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
}

// withEFSTunnels has a source also serve each node's EFS tunnel, when the deployment's
// homes are on EFS: read in the same scrape, through the reader pool, and a read that
// fails fails the source rather than report a fleet with no tunnel.
func withEFSTunnels(source MetricsSource, ledger efsTunnelLedger, cfg *config.Config, now func() time.Time,
) MetricsSource {
	fileSystem := efsHomesFileSystem(cfg)
	if fileSystem == "" {
		return source
	}

	read := source.read
	source.families = append(append([]metrics.Family(nil), source.families...), efsTunnelFamily)

	source.read = func(ctx context.Context) (metrics.Snapshot, error) {
		snap, err := read(ctx)
		if err != nil {
			return nil, err
		}

		samples, err := efsTunnelSamples(ctx, ledger, fileSystem, now)
		if err != nil {
			return nil, err
		}

		snap[familyEFSHomeTunnel] = samples

		return snap, nil
	}

	return source
}

// efsTunnelSamples is every node that runs workspaces in each of the family's states.
func efsTunnelSamples(ctx context.Context, ledger efsTunnelLedger, fileSystem string, now func() time.Time,
) ([]metrics.Sample, error) {
	nodes, err := ledger.WorkspaceNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("workspace nodes: %w", err)
	}

	probes, err := ledger.EFSHomeProbes(ctx)
	if err != nil {
		return nil, fmt.Errorf("EFS home probes: %w", err)
	}

	byNode := map[string]alloc.EFSHomeProbe{}
	for _, p := range probes {
		byNode[p.Node] = p
	}

	// AFTER THE READS, so an answer recorded while they ran is not younger than the clock.
	at := now()

	var out []metrics.Sample

	for _, n := range nodes {
		if !n.Runs {
			continue
		}

		p, answered := byNode[n.Name]
		v := JudgeEFSTunnel(n, p, answered, fileSystem, at)

		counts := map[string]float64{"reached": float64(len(v.Reached)), "not_reached": float64(len(v.NotReached))}
		if v.Unchecked != "" {
			counts = map[string]float64{"unchecked": 1}
		}

		for _, state := range efsTunnelStates {
			out = append(out, metrics.Sample{Labels: []string{n.Name, state}, Value: counts[state]})
		}
	}

	return out, nil
}

// efsHomesFileSystem is the deployment's EFS homes file system, "" when homes are not on
// EFS.
func efsHomesFileSystem(cfg *config.Config) string {
	if cfg == nil || cfg.Server == nil || cfg.Server.Workspaces == nil || cfg.Server.Workspaces.Homes == nil ||
		cfg.Server.Workspaces.Homes.Backend != config.HomesEFS || cfg.Server.Workspaces.Homes.EFS == nil {
		return ""
	}

	return cfg.Server.Workspaces.Homes.EFS.FileSystemID
}
