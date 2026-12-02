package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/regularfile"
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
	// conf is the ceph.conf every command names, as it was read at start; nil in a test
	// whose client names none.
	conf *pinnedConf
}

// cephHomesClient is what CephFSHomes asks of the cluster: internal/store/ceph's Homes, or a
// test's.
type cephHomesClient interface {
	Name(owner agentauth.Owner) string
	Entity(name, compute string) string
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
//
// ITS ceph.conf IS READ ONCE, AT START, and every command this process runs names that
// copy (#1157, #1214): the ceph client takes the cluster from the conf it is handed and
// does not hold it to an fsid (`--fsid` another cluster's was answered by that cluster,
// measured on 20.2.0 against 20.2.3, 2026-12-02), so a conf repointed while this process
// runs would let a key be authorized on one cluster and its absence proved on another. A
// cluster moved is this control plane's next start's, which holds every key given before
// could-not-tell at its place.
func NewCephFSHomes(cfg config.CephFSHomesConfig, deployment string) (*CephFSHomes, error) {
	return newCephFSHomes(cfg, deployment, func(cfg config.CephFSHomesConfig, deployment string) (cephHomesClient,
		error,
	) {
		return ceph.NewHomes(cfg, deployment)
	})
}

// newCephFSHomes is NewCephFSHomes over the store newHomes builds, which a test replaces.
func newCephFSHomes(cfg config.CephFSHomesConfig, deployment string,
	newHomes func(config.CephFSHomesConfig, string) (cephHomesClient, error),
) (*CephFSHomes, error) {
	conf, err := pinCephConf(cfg.ConfPath)
	if err != nil {
		return nil, fmt.Errorf("server.workspaces.homes.cephfs: %w", err)
	}

	cfg.ConfPath = conf.path

	homes, err := newHomes(cfg, deployment)
	if err != nil {
		conf.remove()

		return nil, fmt.Errorf("server.workspaces.homes.cephfs: %w", err)
	}

	return &CephFSHomes{homes: homes, conf: conf}, nil
}

// pinnedConf is the homes cluster's ceph.conf as this process read it at start, and the
// copy of it every command names.
type pinnedConf struct {
	mu   sync.Mutex
	raw  []byte
	path string
}

// PinnedHomesConf is the homes cluster's ceph.conf at path (config.DefaultCephConf when
// empty), copied as the control plane copies it at its start, and what removes the copy:
// `billet check` asks the cluster through one snapshot, as the controller does, so a conf
// replaced while it runs cannot join two clusters' answers in one report.
func PinnedHomesConf(path string) (string, func(), error) {
	c, err := pinCephConf(path)
	if err != nil {
		return "", nil, err
	}

	return c.path, c.remove, nil
}

// pinCephConf reads the ceph.conf at path (config.DefaultCephConf when empty) and writes
// it into a directory of this process's own (0700, the file 0600), under the same name:
// the ceph client takes its cluster's name, and so the keyring it looks for, from the
// conf's file name.
func pinCephConf(path string) (*pinnedConf, error) {
	if path == "" {
		path = config.DefaultCephConf
	}

	raw, err := regularfile.ReadFile(path, config.MaxCephConf, regularfile.Options{})
	if err != nil {
		return nil, fmt.Errorf("read the homes cluster's ceph.conf: %w", err)
	}

	dir, err := os.MkdirTemp("", "billet-homes-conf-")
	if err != nil {
		return nil, fmt.Errorf("keep the homes cluster's ceph.conf: %w", err)
	}

	c := &pinnedConf{raw: raw, path: filepath.Join(dir, filepath.Base(path))}
	if err := c.ensure(); err != nil {
		c.remove()

		return nil, err
	}

	return c, nil
}

// ensure puts the copy back as it was read at start when anything removed or changed it:
// a temporary directory is cleaned by age (systemd-tmpfiles, macOS), and a long-running
// control plane may run no command for longer than that. Called before each command.
func (c *pinnedConf) ensure() error {
	if c == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// THE DIRECTORY THIS PROCESS'S OWN, proved every time before the copy in it is trusted: a
	// cleaner that removed it leaves its name free, and a directory another account made there
	// would let that account change the conf between this check and the command. Anything
	// else refuses, and the key waits, or stays owed, until a restart pins the conf again.
	dir := filepath.Dir(c.path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("keep the homes cluster's ceph.conf: %w", err)
	}

	if err := ownPrivateDir(dir); err != nil {
		return fmt.Errorf("keep the homes cluster's ceph.conf: %w", err)
	}

	// THE COPY ITSELF, NEVER WHAT A LINK AT ITS NAME NAMES: a link is replaced below by a file.
	if got, err := regularfile.ReadFile(c.path, config.MaxCephConf, regularfile.Options{NoFollow: true}); err == nil &&
		bytes.Equal(got, c.raw) {
		return nil
	}

	tmp, err := os.CreateTemp(dir, ".conf-")
	if err != nil {
		return fmt.Errorf("keep the homes cluster's ceph.conf: %w", err)
	}

	_, werr := tmp.Write(c.raw)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}

	if werr == nil {
		werr = os.Rename(tmp.Name(), c.path)
	}

	if werr != nil {
		_ = os.Remove(tmp.Name())

		return fmt.Errorf("keep the homes cluster's ceph.conf: %w", werr)
	}

	return nil
}

// remove takes the copy away, and its directory only once nothing else is in it: never a
// removal of whatever a name another may have taken holds.
func (c *pinnedConf) remove() {
	c.mu.Lock()
	defer c.mu.Unlock()

	_ = os.Remove(c.path)
	_ = os.Remove(filepath.Dir(c.path))
}

// ownPrivateDir is nil only for a directory, not a link to one, that this process's user
// owns and no one else may enter.
func ownPrivateDir(dir string) error {
	info, err := os.Lstat(dir)

	switch {
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case info.Mode().Perm() != 0o700:
		return fmt.Errorf("%s is %v, not 0700", dir, info.Mode().Perm())
	case ownerOf(info) != int64(os.Geteuid()):
		return fmt.Errorf("%s is not this process's user's", dir)
	}

	return nil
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

	if err := h.conf.ensure(); err != nil {
		return nodeapi.HomeDelivery{}, err
	}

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
func (h *CephFSHomes) Where(ctx context.Context) (string, error) {
	if err := h.conf.ensure(); err != nil {
		return "", err
	}

	return h.homes.Where(ctx)
}

// Given is where the key in home was given, in Where's terms.
func (h *CephFSHomes) Given(home nodeapi.HomeDelivery) (string, error) {
	if home.Ceph == nil || home.Ceph.FSID == "" {
		return "", errors.New("app: the home names no cluster")
	}

	return h.homes.WhereOf(home.Ceph.FSID), nil
}

// Entity is the cephx name the key compute mounts owner's home with is authorized under.
func (h *CephFSHomes) Entity(owner nodeapi.HomeOwner, compute string) string {
	return h.homes.Entity(h.homes.Name(agentauth.Owner{Org: owner.Org, User: owner.User}), compute)
}

// Revoke ends compute's key to owner's home, named entity, at place: nil only on proof the
// key is gone, at place, which the store must say it is before the revocation and after
// it, and under the name recorded, which this control plane must still derive for it.
func (h *CephFSHomes) Revoke(ctx context.Context, owner nodeapi.HomeOwner, compute, place, entity string) error {
	// THE NAME RECORDED, OR NO ANSWER: the store revokes by the name it derives, and an
	// absence proved of another name says nothing of the key's.
	if derived := h.Entity(owner, compute); derived != entity {
		return fmt.Errorf("the key was authorized as %s, and this control plane names it %s now, so whether it is "+
			"revoked cannot be told here", entity, derived)
	}

	if err := h.conf.ensure(); err != nil {
		return err
	}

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
