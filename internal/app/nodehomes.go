package app

import (
	"context"
	"fmt"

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
	}, nil
}

// Detach revokes the key compute mounted the owner's home with.
func (c cephHomes) Detach(ctx context.Context, compute string, req agentauth.HomeRequest) error {
	return c.homes.Revoke(ctx, req.Owner, compute)
}

// NodeHomes is the home backends a node provisions, by kind: cephfs where its
// node.ceph.homes names a volume. A block that cannot be built fails the node's start,
// as a misconfigured ceph block does, rather than leaving a node that says it runs
// workspaces and can give none its home.
func NodeHomes(cfg *config.Config, deployment string) (map[string]node.HomeAttacher, error) {
	if cfg.Node == nil || cfg.Node.Ceph == nil || cfg.Node.Ceph.Homes == nil {
		return nil, nil
	}

	homes, err := ceph.NewHomes(*cfg.Node.Ceph, deployment)
	if err != nil {
		return nil, fmt.Errorf("node.ceph.homes: %w", err)
	}

	return map[string]node.HomeAttacher{nodeapi.HomeBackendCephFS: cephHomes{homes: homes}}, nil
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

	for _, kind := range []string{nodeapi.HomeBackendCephFS} {
		if _, ok := homes[kind]; ok {
			out = append(out, nodeapi.HomeBackend{Kind: kind})
		}
	}

	return out
}
