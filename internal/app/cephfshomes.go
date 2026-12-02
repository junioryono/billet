package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// CephFSHomes is the control plane's cephfs homes (#513, #1157): it alone holds the
// identity that provisions an owner's subvolume and authorizes a key for each workspace
// compute, proved confined to that subvolume, which a start carries to its node; and it
// revokes each compute's key once the compute is proved gone (#1214), so no node holds
// what could create, read or revoke another owner's home, and none is relied on to
// revoke one.
type CephFSHomes struct {
	homes cephHomesClient
}

// cephHomesClient is what CephFSHomes asks of the cluster: internal/store/ceph's Homes, or a
// test's.
type cephHomesClient interface {
	Ensure(ctx context.Context, owner agentauth.Owner, compute string) (agentauth.Home, error)
	Revoke(ctx context.Context, owner agentauth.Owner, compute string) error
	Where(ctx context.Context) (string, error)
	WhereOf(fsid string) string
}

var (
	_ workspacectl.Homes       = (*CephFSHomes)(nil)
	_ workspacectl.HomeRevoker = (*CephFSHomes)(nil)
)

// NewCephFSHomes builds the control plane's cephfs homes from
// server.workspaces.homes.cephfs and its deployment.
func NewCephFSHomes(cfg config.CephFSHomesConfig, deployment string) (*CephFSHomes, error) {
	homes, err := ceph.NewHomes(cfg, deployment)
	if err != nil {
		return nil, fmt.Errorf("server.workspaces.homes.cephfs: %w", err)
	}

	return &CephFSHomes{homes: homes}, nil
}

// Backend is config.HomesCephFS.
func (*CephFSHomes) Backend() string { return config.HomesCephFS }

// RenewAfter is zero: a cephfs home's key does not lapse; it is revoked.
func (*CephFSHomes) RenewAfter() time.Duration { return 0 }

// Current is always nil: a key made a moment ago is made again by its next start anyway.
func (*CephFSHomes) Current(context.Context, nodeapi.HomeDelivery) error { return nil }

// Named is ws's owner's cephfs home, by GitHub's ids, as a destroy names it: no key.
func (*CephFSHomes) Named(_ context.Context, ws workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, false, nil
	}

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}, true, nil
}

// Home provisions ws's owner's home and authorizes the key cmp mounts it with, proved
// confined to it. The controller records the key owed before it asks.
func (h *CephFSHomes) Home(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (nodeapi.HomeDelivery,
	error,
) {
	// BY GITHUB'S IDS ONLY: a home named after a login would follow the name to whoever
	// takes it next, so an owner the ledger has no ids for has no home.
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: its owner was not recorded by GitHub's ids, and a home is "+
			"kept by them", workspacectl.ErrHomeRefused)
	}

	owner := agentauth.Owner{Org: ws.OrganisationID, User: ws.OwnerID}

	home, err := h.homes.Ensure(ctx, owner, cmp.ID)

	switch {
	case errors.Is(err, ceph.ErrNotACompute):
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	case err != nil:
		return nodeapi.HomeDelivery{}, err
	}

	monitors := make([]string, 0, len(home.Monitors))
	for _, m := range home.Monitors {
		monitors = append(monitors, m.String())
	}

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		Ceph: &nodeapi.CephHomeDelivery{FSID: home.FSID, Monitors: monitors, FS: home.FS, Path: home.Path,
			Entity: home.Entity, Key: nodeapi.NewCredential(home.Key.Reveal())},
	}, nil
}

// Where is the cluster, by its fsid, and the volume and group a key made now would be
// given at.
func (h *CephFSHomes) Where(ctx context.Context) (string, error) { return h.homes.Where(ctx) }

// Given is where the key in home was given, in Where's terms.
func (h *CephFSHomes) Given(home nodeapi.HomeDelivery) (string, error) {
	if home.Ceph == nil || home.Ceph.FSID == "" {
		return "", errors.New("app: the home names no cluster")
	}

	return h.homes.WhereOf(home.Ceph.FSID), nil
}

// Revoke ends compute's key to owner's home at place: nil only on proof the key is gone,
// at place, which the store must say it is before the revocation and after it.
func (h *CephFSHomes) Revoke(ctx context.Context, owner nodeapi.HomeOwner, compute, place string) error {
	where, err := h.homes.Where(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("where this control plane's homes are could not be told: %w", err)
	case where != place:
		return fmt.Errorf("the key was given at %s, and this control plane's homes are at %s now, so whether it is "+
			"revoked cannot be told here", place, where)
	}

	if err := h.homes.Revoke(ctx, agentauth.Owner{Org: owner.Org, User: owner.User}, compute); err != nil {
		return err
	}

	// STILL THE SAME STORE AFTERWARDS: one whose configuration moved while the revoke ran
	// proved the key's absence somewhere it may never have been.
	after, err := h.homes.Where(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("after the revocation, where this control plane's homes are could not be told: %w", err)
	case after != place:
		return fmt.Errorf("this control plane's homes moved to %s while the key was revoked at %s", after, place)
	}

	return nil
}
