package app

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/store/ceph"
)

// cephHomes attaches a workspace owner's home on the node's CephFS homes volume
// (node.ceph.homes, #513): a key for each compute, proved confined to the owner's
// subvolume before it is handed out, and revoked once that compute's VMM is gone.
type cephHomes struct {
	homes *ceph.Homes
}

// Where is the cluster, by its fsid, and the volume and group this node's homes are in.
func (c cephHomes) Where(ctx context.Context) (string, error) { return c.homes.Where(ctx) }

// Attach provisions the owner's home and the key compute mounts it with.
func (c cephHomes) Attach(ctx context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment,
	error,
) {
	home, err := c.homes.Ensure(ctx, req.Owner, compute)
	if err != nil {
		return node.HomeAttachment{}, err
	}

	return node.HomeAttachment{
		Guest:   agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &home},
		Storage: c.homes.Network(),
		Where:   c.homes.WhereOf(home.FSID),
	}, nil
}

// Detach revokes the key compute mounted the owner's home with.
func (c cephHomes) Detach(ctx context.Context, compute string, req agentauth.HomeRequest) error {
	return c.homes.Revoke(ctx, req.Owner, compute)
}

// NodeHomes is the home backends a node provisions, by kind: cephfs where its
// node.ceph.homes names a volume, and efs where its node.efs_homes names a file system. A
// block that cannot be built fails the node's start, as a misconfigured ceph block does,
// rather than leaving a node that says it runs workspaces and can give none its home.
func NodeHomes(cfg *config.Config, deployment string) (map[string]node.HomeAttacher, error) {
	out := map[string]node.HomeAttacher{}

	if cfg.Node == nil {
		return out, nil
	}

	if cfg.Node.Ceph != nil && cfg.Node.Ceph.Homes != nil {
		homes, err := ceph.NewHomes(*cfg.Node.Ceph, deployment)
		if err != nil {
			return nil, fmt.Errorf("node.ceph.homes: %w", err)
		}

		out[config.HomesCephFS] = cephHomes{homes: homes}
	}

	if cfg.Node.EFSHomes != nil {
		out[config.HomesEFS] = newEFSHomes(*cfg.Node.EFSHomes)
	}

	return out, nil
}

// NodeHomeRecords is the directory a node records each compute's home in, under its
// node.state_dir: given whether or not it provisions homes now, so a record left from
// before is still let go of, or refused could-not-tell, never forgotten.
func NodeHomeRecords(cfg *config.Config) string {
	if cfg.Node == nil || cfg.Node.StateDir == "" {
		return ""
	}

	return filepath.Join(cfg.Node.StateDir, "homes")
}

// WorkspaceCapabilityWithHomes is a node's workspace capability with the home backends
// it provisions: none for a node that runs no workspace, which a home is never asked of.
func WorkspaceCapabilityWithHomes(c *nodeapi.WorkspaceCapability,
	homes map[string]node.HomeAttacher,
) *nodeapi.WorkspaceCapability {
	if c == nil || !c.Runs {
		return c
	}

	out := *c
	out.Homes = homeBackends(homes)

	return &out
}

// homeBackends is what a registration says of homes: each backend this node
// provisions, by kind.
func homeBackends(homes map[string]node.HomeAttacher) []nodeapi.HomeBackend {
	if len(homes) == 0 {
		return nil
	}

	var out []nodeapi.HomeBackend

	for _, kind := range []string{config.HomesCephFS, config.HomesEFS} {
		if _, ok := homes[kind]; ok {
			out = append(out, nodeapi.HomeBackend{Kind: kind})
		}
	}

	return out
}
