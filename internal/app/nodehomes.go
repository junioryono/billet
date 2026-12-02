package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
)

// cephHomesWhere is where a node's cephfs homes are, in its records' terms: the control
// plane's, which provisions each and revokes each key (#1157). A record a node wrote when
// it provisioned homes itself names a cluster, and is could-not-tell here, held for an
// operator, since its key was minted by an identity no row of the ledger names.
const cephHomesWhere = "cephfs, provisioned by the control plane"

// cephHomes carries a workspace owner's cephfs home to its guest (node.ceph.homes,
// #513): the subvolume and the key the control plane authorized for the compute alone,
// which the node hands the guest's root receiver, and the cluster's public network, which
// the guest's egress is given by the storage mark the host's guard admits.
//
// IT HOLDS NO IDENTITY (#1157): nothing here can make, read or revoke a key, so a node
// at any site holds nothing that reaches another owner's home; the control plane revokes
// each compute's key once its compute is proved gone (#1214).
type cephHomes struct {
	network []netip.Prefix
}

// Where is the control plane's, which provisions every cephfs home.
func (cephHomes) Where(context.Context) (string, error) { return cephHomesWhere, nil }

// Attach hands the guest the home the control plane provisioned for compute, refusing one
// carrying no key, one whose key is not this compute's, and one whose monitors the guest
// could not reach.
func (c cephHomes) Attach(_ context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment,
	error,
) {
	if req.Ceph == nil {
		return node.HomeAttachment{}, errors.New("the control plane provisions every cephfs home and this start " +
			"carries no key; upgrade the control plane")
	}

	home := *req.Ceph
	if err := home.Validate(); err != nil {
		return node.HomeAttachment{}, err
	}

	// THIS COMPUTE'S KEY AND NO OTHER: a key is authorized per compute and named for it
	// (ceph.Homes.Entity), so one naming another compute is another guest's.
	if !strings.HasSuffix(home.Entity, "-"+compute) {
		return node.HomeAttachment{}, fmt.Errorf("the cephfs home's key %s is not compute %s's", home.Entity, compute)
	}

	// A GUEST REACHES ONLY node.ceph.homes.public_network, so a monitor outside it is one
	// the mount would try and never reach: refused here, naming the setting.
	for _, m := range home.Monitors {
		if !slices.ContainsFunc(c.network, func(p netip.Prefix) bool { return p.Contains(m.Addr()) }) {
			return node.HomeAttachment{}, fmt.Errorf("the cephfs home's monitor %s is outside "+
				"node.ceph.homes.public_network %v, so its guest could not reach it", m, c.network)
		}
	}

	return node.HomeAttachment{
		Guest:   agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &home},
		Storage: slices.Clone(c.network),
		Where:   cephHomesWhere,
	}, nil
}

// Detach holds nothing to let go of: the key is the control plane's to revoke, once the
// compute is proved gone, and its guest held the only copy.
func (cephHomes) Detach(context.Context, string, agentauth.HomeRequest) error { return nil }

// NodeHomes is the home backends a node carries, by kind: cephfs where its
// node.ceph.homes names the cluster's public network, and efs where its node.efs_homes
// names a file system. A block that cannot be built fails the node's start, as a
// misconfigured ceph block does, rather than leaving a node that says it runs workspaces
// and can give none its home.
func NodeHomes(cfg *config.Config) (map[string]node.HomeAttacher, error) {
	out := map[string]node.HomeAttacher{}

	if cfg.Node == nil {
		return out, nil
	}

	if cfg.Node.Ceph != nil && cfg.Node.Ceph.Homes != nil {
		network, err := config.CephPublicNetwork(cfg.Node.Ceph.Homes.PublicNetwork)
		if err != nil {
			return nil, fmt.Errorf("node.ceph.homes: %w", err)
		}

		out[config.HomesCephFS] = cephHomes{network: network}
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
