package ceph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
)

// Homes provisions workspace owners' credential homes (ADR-017, #513): a CephFS
// subvolume per owner, and a cephx key that may mount that subvolume and reach its
// own RADOS namespace and nothing else.
//
// THE STORAGE SERVICE IS THE BOUNDARY, NOT THE GUEST. A home is mounted by guest
// root, who holds its key and can speak to the cluster directly, so what keeps one
// owner out of another's home is the key's caps, enforced by the MDS for the
// filesystem and by the OSDs for objects. Ensure proves those caps by reading them
// back before it hands a key out, and refuses a key it cannot prove.
//
// IT DRIVES THE VOLUMES MODULE THROUGH THE `ceph` COMMAND, with an identity of its
// own whose mgr caps name only the subvolume commands in one group, and whose mon
// caps let it read back only the keys under its own entity prefix. Measured on
// 19.2.3 and 20.2.0 on 2026-11-30 (docs/reference/records/credential-homes.md): it
// cannot create, list or export any other entity, `authorize` refuses an entity the
// module did not create, and a group or volume its caps do not name is refused.
type Homes struct {
	cfg        config.CephHomesConfig
	conf       string
	deployment string
	network    []netip.Prefix
	ceph       string
	run        runner
	wait       time.Duration
}

// HomesOption configures Homes.
type HomesOption func(*Homes)

// withHomesRunner replaces the process runner, so a test asserts the arguments
// billet builds.
func withHomesRunner(r runner) HomesOption {
	return func(h *Homes) {
		if r != nil {
			h.run = r
			h.ceph = "ceph"
		}
	}
}

// Ceph's errnos, as the `ceph` command exits with them (measured, 19.2.3 and 20.2.0).
const (
	exitENOENT = 2
	exitEACCES = 13
)

// ErrIsolationUnproved is a home whose key billet could not prove is confined to
// it. The key is never handed out.
var ErrIsolationUnproved = errors.New("ceph: the home's key is not proved confined to its own subvolume")

// NewHomes builds the homes client for a node's ceph block and its deployment.
func NewHomes(cfg config.CephConfig, deployment string, opts ...HomesOption) (*Homes, error) {
	if cfg.Homes == nil {
		return nil, errors.New("ceph: node.ceph.homes is not set, so this node provisions no credential homes")
	}

	if errs := config.CheckCephHomes(*cfg.Homes, cfg.User); len(errs) > 0 {
		return nil, fmt.Errorf("ceph: %w", errors.Join(errs...))
	}

	if err := deploymentid.Validate(deployment); err != nil {
		return nil, fmt.Errorf("ceph: %w", err)
	}

	network, err := config.CephPublicNetwork(cfg.Homes.PublicNetwork)
	if err != nil {
		return nil, fmt.Errorf("ceph: %w", err)
	}

	h := &Homes{cfg: *cfg.Homes, conf: cfg.ConfPath, deployment: deployment, network: network, run: execRunner,
		wait: DefaultTimeout}
	for _, opt := range opts {
		opt(h)
	}

	if h.ceph == "" {
		bin, err := exec.LookPath("ceph")
		if err != nil {
			return nil, fmt.Errorf("%w: billet drives the volumes module through it, so a node with "+
				"credential homes needs the ceph client package installed: %w", ErrNoClient, err)
		}

		h.ceph = bin
	}

	return h, nil
}

// Name is the subvolume an owner's home is: from the deployment and the owner's
// ids, so it is the same on every node and in no other deployment, and names no
// one in the cluster's own listings.
func (h *Homes) Name(owner agentauth.Owner) string {
	sum := sha256.Sum256([]byte("billet-home\x00" + h.deployment + "\x00" + strconv.FormatInt(owner.Org, 10) +
		"\x00" + strconv.FormatInt(owner.User, 10)))

	return "h" + hex.EncodeToString(sum[:16])
}

// Entity is the cephx name of the key one compute mounts a home with, without
// `client.`: under the prefix the provisioning identity may read back, which names its
// volume and group, then the home and the compute.
//
// ONE KEY PER COMPUTE, NOT PER OWNER (#513): a workspace's key is revoked once its VMM is
// proved gone, and a key the owner's other workspaces shared would evict them with it.
// A home holds as many keys as its owner has workspaces, each with the same caps.
func (h *Homes) Entity(name, compute string) string {
	return EntityPrefix(h.cfg.FS, h.cfg.Group) + name + "-" + compute
}

// computeRe is a compute lease's id as the control plane gives one: 32 lower-case hex
// characters (workspace.CheckID), spelled here because a store imports no control plane.
var computeRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ErrNotACompute is a key asked for a compute whose id is not one.
var ErrNotACompute = errors.New("ceph: a home's key is named for a compute, and that is not a compute's id")

// EntityPrefix is the start of every home key's name in a volume's group, which the
// provisioning identity's `auth get` and `authorize` caps are restricted to.
//
// THE VOLUME AND THE GROUP, EACH ENDED BY A DASH NEITHER MAY HOLD. Two deployments
// on one cluster each have a volume of their own, and may name their groups alike;
// a prefix of the group alone would let either read the other's keys. Neither name
// holds a '-' (config's rule), so no deployment's prefix starts another's.
func EntityPrefix(fs, group string) string {
	return "billet-home-" + fs + "-" + group + "-"
}

// Network is the public network a guest carrying one of these homes may reach.
func (h *Homes) Network() []netip.Prefix { return slices.Clone(h.network) }

func (h *Homes) cmd(ctx context.Context, command ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, h.wait)
	defer cancel()

	args := []string{"--id", h.cfg.User}
	if h.conf != "" {
		args = append(args, "--conf", h.conf)
	}

	if h.cfg.KeyringPath != "" {
		args = append(args, "--keyring", h.cfg.KeyringPath)
	}

	args = append(args, "--format", "json")

	return h.run(ctx, h.ceph, append(args, command...))
}

// subvolumeInfo is what `fs subvolume info` says that Ensure decides from.
type subvolumeInfo struct {
	Path       string          `json:"path"`
	Namespace  string          `json:"pool_namespace"`
	DataPool   string          `json:"data_pool"`
	BytesQuota json.RawMessage `json:"bytes_quota"`
	State      string          `json:"state"`
	Type       string          `json:"type"`
}

// Ensure provisions an owner's home, authorizes the key compute mounts it with, proves
// the key is confined to it, and returns what a guest needs to mount it. Every step is
// idempotent.
func (h *Homes) Ensure(ctx context.Context, owner agentauth.Owner, compute string) (agentauth.Home, error) {
	if err := owner.Validate(); err != nil {
		return agentauth.Home{}, err
	}

	if !computeRe.MatchString(compute) {
		return agentauth.Home{}, ErrNotACompute
	}

	name := h.Name(owner)
	entity := h.Entity(name, compute)
	size := strconv.FormatInt(int64(h.cfg.Size), 10)

	// NAMESPACE-ISOLATED, ALWAYS. Without it the subvolume's objects share the data
	// pool's default namespace and `authorize` writes a pool-wide OSD cap, which
	// would read every other home's objects. Create on an existing subvolume
	// re-applies the size and mode (measured), so this converges a changed quota.
	if _, err := h.cmd(ctx, "fs", "subvolume", "create", h.cfg.FS, name, "--group_name", h.cfg.Group,
		"--size", size, "--namespace-isolated", "--mode", "0700"); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: create the home %s: %w", name, err)
	}

	info, err := h.info(ctx, name, size)
	if err != nil {
		return agentauth.Home{}, err
	}

	// `authorize` PRINTS NOTHING (measured), so the key is read back below with the
	// caps it carries, which is the proof. A second authorize of the same entity
	// keeps its key.
	if _, err := h.cmd(ctx, "fs", "subvolume", "authorize", h.cfg.FS, name, entity, "--group_name", h.cfg.Group,
		"--access_level", "rw"); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: authorize the home %s's key: %w", name, err)
	}

	key, err := h.provedKey(ctx, entity, info)
	if err != nil {
		return agentauth.Home{}, err
	}

	// AND THE VOLUME STILL THIS DEPLOYMENT'S ALONE, at the moment a key is handed out:
	// another group's identity in it could add its own caps to this key, or reach
	// every object in it (checkVolumeAlone).
	if err := h.checkVolumeAlone(ctx); err != nil {
		return agentauth.Home{}, fmt.Errorf("%w: %w", ErrIsolationUnproved, err)
	}

	fsid, monitors, err := h.monitors(ctx)
	if err != nil {
		return agentauth.Home{}, err
	}

	home := agentauth.Home{FSID: fsid, Monitors: monitors, FS: h.cfg.FS, Path: info.Path, Entity: entity, Key: key}
	if err := home.Validate(); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: the home %s: %w", name, err)
	}

	return home, nil
}

// info reads the subvolume back and refuses one that is not an isolated home of
// the configured size.
func (h *Homes) info(ctx context.Context, name, size string) (subvolumeInfo, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)
	if err != nil {
		return subvolumeInfo{}, fmt.Errorf("ceph: read the home %s back: %w", name, err)
	}

	var info subvolumeInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's info is not what `fs subvolume info` prints", name)
	}

	// THE NAMESPACE MUST NAME THE GROUP. A key's OSD cap names its namespace, and a
	// namespace that does not carry the group is one any group's identity can reach:
	// on 19.2.3 the namespace is fsvolumens_<name>, and one group's identity created
	// a subvolume of another group's home's name, was authorized for it, and read that
	// home's objects; on 20.2.0 it is fsvolumens__<group>_<name> and the same theft
	// was refused (measured 2026-11-30). A group holds no '_' (config's rule), so the
	// group-qualified name cannot be forged by splitting a group and a name otherwise.
	// It is read and held to that form, never derived and used.
	wantNamespace := "fsvolumens__" + h.cfg.Group + "_" + name

	switch {
	case info.State != "complete" || info.Type != "subvolume":
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s is %q, %q, not a complete subvolume", name,
			info.State, info.Type)
	case info.Namespace == "":
		return subvolumeInfo{}, fmt.Errorf("%w: the home %s has no isolated RADOS namespace, so its key "+
			"would reach the whole data pool; it is refused, never repaired", ErrIsolationUnproved, name)
	case info.Namespace != wantNamespace:
		return subvolumeInfo{}, fmt.Errorf("%w: the home %s's RADOS namespace %q does not name its group, so "+
			"another group's provisioning identity could be given a key to it; credential homes need a "+
			"cluster whose volumes module puts the group in the namespace (Ceph 20 does, 19 does not)",
			ErrIsolationUnproved, name, info.Namespace)
	case info.DataPool == "":
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s names no data pool", name)
	case string(info.BytesQuota) != size:
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's quota is %s, not the %s billet set", name,
			info.BytesQuota, size)
	case !strings.HasPrefix(info.Path, "/volumes/"+h.cfg.Group+"/"+name+"/") || path.Clean(info.Path) != info.Path:
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's path is not under its group", name)
	}

	return info, nil
}

// provedKey reads the entity's key with its caps, and returns the key only if the
// caps are exactly the three a confined home's key carries.
//
// EXACTLY, NOT AT LEAST. A cap added beside these (an `allow *` on mon, a `p` or
// `s` on mds, a second pool) widens the key, and a reader that checks only for the
// expected caps' presence would hand it out.
func (h *Homes) provedKey(ctx context.Context, entity string, info subvolumeInfo) (agentauth.Secret, error) {
	out, err := h.cmd(ctx, "auth", "get", "client."+entity)
	if err != nil {
		return "", fmt.Errorf("%w: its key could not be read back: %w", ErrIsolationUnproved, err)
	}

	// THE OUTPUT CARRIES THE KEY, so nothing below quotes it.
	var got []struct {
		Entity string            `json:"entity"`
		Key    string            `json:"key"`
		Caps   map[string]string `json:"caps"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 1 {
		return "", fmt.Errorf("%w: `auth get` did not answer with one entity", ErrIsolationUnproved)
	}

	if got[0].Entity != "client."+entity {
		return "", fmt.Errorf("%w: `auth get` answered for another entity", ErrIsolationUnproved)
	}

	want := map[string]string{
		"mds": "allow rw path=" + info.Path,
		"mon": "allow r",
		"osd": "allow rw pool=" + info.DataPool + " namespace=" + info.Namespace,
	}
	if !maps.Equal(got[0].Caps, want) {
		return "", fmt.Errorf("%w: client.%s carries caps %v, and a confined home's key carries exactly %v",
			ErrIsolationUnproved, entity, got[0].Caps, want)
	}

	return agentauth.Secret(got[0].Key), nil
}

// monitors reads the cluster's fsid and its monitors' msgr2 addresses, refusing a
// monitor a guest could not reach.
// Where is the cluster, volume and group this node's homes are in, by the cluster's own
// fsid as its monitors answer it, never by the path of a configuration that could name
// another cluster tomorrow. The fsid alone: whether a guest could reach the monitors is
// Ensure's question, and a monitor map that changed since a key was given must not hold
// that key's revocation.
func (h *Homes) Where(ctx context.Context) (string, error) {
	out, err := h.cmd(ctx, "mon", "dump")
	if err != nil {
		return "", fmt.Errorf("ceph: read the cluster's fsid: %w", err)
	}

	var dump struct {
		FSID string `json:"fsid"`
	}

	if err := json.Unmarshal(out, &dump); err != nil || !fsidRe.MatchString(dump.FSID) {
		return "", errors.New("ceph: the monitor map names no fsid")
	}

	return h.WhereOf(dump.FSID), nil
}

// WhereOf is Where's answer for the cluster fsid names: what a home given there says of
// where it was given.
func (h *Homes) WhereOf(fsid string) string {
	return "cephfs " + fsid + " " + h.cfg.FS + "/" + h.cfg.Group
}

// fsidRe is a cluster's fsid, a UUID.
var fsidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (h *Homes) monitors(ctx context.Context) (string, []netip.AddrPort, error) {
	out, err := h.cmd(ctx, "mon", "dump")
	if err != nil {
		return "", nil, fmt.Errorf("ceph: read the monitors: %w", err)
	}

	var dump struct {
		FSID string `json:"fsid"`
		Mons []struct {
			Name        string `json:"name"`
			PublicAddrs struct {
				Addrvec []struct {
					Type string `json:"type"`
					Addr string `json:"addr"`
				} `json:"addrvec"`
			} `json:"public_addrs"`
		} `json:"mons"`
	}
	if err := json.Unmarshal(out, &dump); err != nil {
		return "", nil, errors.New("ceph: the monitor map is not what `mon dump` prints")
	}

	var monitors []netip.AddrPort

	for _, mon := range dump.Mons {
		found := false

		for _, a := range mon.PublicAddrs.Addrvec {
			if a.Type != "v2" {
				continue
			}

			addr, err := netip.ParseAddrPort(a.Addr)
			if err != nil {
				return "", nil, fmt.Errorf("ceph: monitor %s's address is not an address and port", mon.Name)
			}

			// A GUEST REACHES ONLY public_network, so a monitor outside it is one the
			// mount would try and never reach: refused here, naming the setting.
			if !h.inNetwork(addr.Addr()) {
				return "", nil, fmt.Errorf("ceph: monitor %s at %s is outside node.ceph.homes.public_network %v, "+
					"so a guest could not reach it", mon.Name, addr, h.cfg.PublicNetwork)
			}

			monitors = append(monitors, addr)
			found = true
		}

		// msgr2 BECAUSE THE MOUNT ASKS FOR ms_mode=secure, which only msgr2 speaks.
		if !found {
			return "", nil, fmt.Errorf("ceph: monitor %s has no msgr2 address, and a home is mounted over msgr2",
				mon.Name)
		}
	}

	if len(monitors) == 0 {
		return "", nil, errors.New("ceph: the monitor map names no monitor")
	}

	return dump.FSID, monitors, nil
}

func (h *Homes) inNetwork(a netip.Addr) bool {
	for _, p := range h.network {
		if p.Contains(a) {
			return true
		}
	}

	return false
}

// Revoke ends the key compute mounted an owner's home with: the key is removed, its
// sessions are evicted, and the key's absence is then proved. The owner's other keys,
// their other workspaces', are untouched.
//
// THE KEY FIRST. An eviction blocklists the sessions open now, and a guest still
// holding a valid key mounts again under a new nonce the blocklist does not name;
// with the key gone first, nothing can open a session the eviction then misses.
//
// AND PROVED GONE, NOT INFERRED. The volumes module answers ENOENT both for an auth
// id it no longer has and for a subvolume or group it cannot find, and neither says
// the cephx entity is gone, so `auth get` must answer that it does not exist.
//
// WHAT IT DOES NOT END: the volumes module evicts a session only when the root its
// client reported is the subvolume's own path, so a guest that mounted a directory
// inside its home keeps that session, and a RADOS client keeps the tickets it holds,
// until they lapse (an hour by default) or its guest is gone. Fencing those needs an
// MDS-capable identity this node does not hold; a workspace's own destruction ends
// them, so a compute's key is revoked once its VMM is proved gone.
func (h *Homes) Revoke(ctx context.Context, owner agentauth.Owner, compute string) error {
	if err := owner.Validate(); err != nil {
		return err
	}

	if !computeRe.MatchString(compute) {
		return ErrNotACompute
	}

	name := h.Name(owner)
	entity := h.Entity(name, compute)

	// ENOENT IS AN ANSWER: a second deauthorize says the auth id does not exist
	// (measured), and so does one of a home never authorized.
	if _, err := h.cmd(ctx, "fs", "subvolume", "deauthorize", h.cfg.FS, name, entity, "--group_name",
		h.cfg.Group); err != nil && !exitedWith(err, exitENOENT) {
		return fmt.Errorf("ceph: remove the home %s's key: %w", name, err)
	}

	// ANY OTHER FAILURE OF THE EVICTION IS COULD-NOT-TELL. With no session it answers 0
	// (measured); ENOENT says the subvolume, group or volume was not found, which
	// evicted nothing, and is an answer only once the group is read and the subvolume
	// is not in it: an owner's first start whose Ensure failed before the subvolume was
	// made holds no session to evict, and its release would otherwise never be proved.
	if _, err := h.cmd(ctx, "fs", "subvolume", "evict", h.cfg.FS, name, "--group_name", h.cfg.Group,
		"--auth_id", entity); err != nil {
		if !exitedWith(err, exitENOENT) {
			return fmt.Errorf("ceph: could not tell whether the home %s's sessions were evicted: %w", name, err)
		}

		if absentErr := h.subvolumeAbsent(ctx, name); absentErr != nil {
			return fmt.Errorf("ceph: could not tell whether the home %s's sessions were evicted: %w", name,
				errors.Join(err, absentErr))
		}
	}

	// THE OUTPUT OF A KEY THAT IS STILL THERE CARRIES IT, and is dropped unread.
	_, err := h.cmd(ctx, "auth", "get", "client."+entity)

	switch {
	case err == nil:
		return fmt.Errorf("ceph: client.%s still exists after its home was deauthorized, so its key still "+
			"works", entity)
	case exitedWith(err, exitENOENT):
		return nil
	default:
		return fmt.Errorf("ceph: could not tell whether client.%s is gone: %w", entity, err)
	}
}

// subvolumeAbsent is nil only on proof the home name is no subvolume of a group that
// is there: the group read, and the subvolume's own read answering ENOENT.
func (h *Homes) subvolumeAbsent(ctx context.Context, name string) error {
	if _, err := h.cmd(ctx, "fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group); err != nil {
		return fmt.Errorf("the group %s in %s could not be read: %w", h.cfg.Group, h.cfg.FS, err)
	}

	_, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		return fmt.Errorf("the home %s is there, and its eviction answered that it was not found", name)
	case exitedWith(err, exitENOENT):
		return nil
	default:
		return fmt.Errorf("the home %s could not be read: %w", name, err)
	}
}

// HomesReport is what Check found, printed by `billet check` whether or not it
// passed.
type HomesReport struct {
	FS        string
	Group     string
	DataPools []string
	// PoolQuota is each data pool's quota in bytes, 0 for none.
	PoolQuota map[string]int64
	Monitors  []netip.AddrPort
}

// Check proves what a node needs before it provisions a home: the volume and the
// group are there, every data pool carries a quota, every monitor is inside
// public_network, and the provisioning identity cannot read another entity's key.
//
// A FAILED READ IS NOT A PASS. Every question here is yes, no or could not tell,
// and the last fails the check the way no does.
func (h *Homes) Check(ctx context.Context) (HomesReport, error) {
	report := HomesReport{FS: h.cfg.FS, Group: h.cfg.Group, PoolQuota: map[string]int64{}}

	pools, err := h.dataPools(ctx)
	if err != nil {
		return report, err
	}

	report.DataPools = pools

	var errs []error

	if err := h.checkRelease(ctx); err != nil {
		errs = append(errs, err)
	}

	// A HOME'S QUOTA IS ENFORCED BY ITS CLIENT, and its client is guest root holding
	// RADOS write access to its namespace, which writes past it (measured). The pool
	// quota is what bounds the homes, all together, short of the other pools.
	for _, pool := range pools {
		quota, err := h.poolQuota(ctx, pool)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		report.PoolQuota[pool] = quota
		if quota <= 0 {
			errs = append(errs, fmt.Errorf("ceph: the homes data pool %s has no quota, so one guest could fill "+
				"it and the cluster under it; set one with `ceph osd pool set-quota %s max_bytes <bytes>`",
				pool, pool))
		}
	}

	if _, err := h.cmd(ctx, "fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group); err != nil {
		errs = append(errs, fmt.Errorf("ceph: the group %s in %s could not be read; it must exist, and %s's "+
			"mgr caps must name it: %w", h.cfg.Group, h.cfg.FS, h.cfg.User, err))
	}

	if err := h.checkVolumeAlone(ctx); err != nil {
		errs = append(errs, err)
	}

	if _, monitors, err := h.monitors(ctx); err != nil {
		errs = append(errs, err)
	} else {
		report.Monitors = monitors
	}

	errs = append(errs, h.checkNarrow(ctx)...)

	return report, errors.Join(errs...)
}

// checkVolumeAlone proves the volume was made for this deployment's homes (its
// pools carry the marker) and holds this deployment's group and nothing else: no
// other group and no subvolume outside a group.
//
// THE VOLUME IS THE BOUNDARY AGAINST THIS NODE'S OWN IDENTITY. Its caps cannot
// require `--namespace-isolated` (a cap naming namespace_isolated=true refused even
// an isolated create, measured), so a node that lost its provisioning key could
// create an unisolated subvolume in its group, authorize a key under its prefix and
// be given a pool-wide OSD cap: every object in the volume's data pool. That is
// only this deployment's homes, whose keys the node can read already, as long as
// the volume holds nothing else.
func (h *Homes) checkVolumeAlone(ctx context.Context) error {
	if err := h.checkMarked(ctx); err != nil {
		return err
	}

	var groups []struct {
		Name string `json:"name"`
	}

	out, err := h.cmd(ctx, "fs", "subvolumegroup", "ls", h.cfg.FS)
	if err != nil {
		return fmt.Errorf("ceph: could not list the groups in %s: %w", h.cfg.FS, err)
	}

	if err := json.Unmarshal(out, &groups); err != nil {
		return fmt.Errorf("ceph: the groups in %s are not what `fs subvolumegroup ls` prints", h.cfg.FS)
	}

	for _, g := range groups {
		if g.Name != h.cfg.Group {
			return fmt.Errorf("ceph: the volume %s holds the group %q beside %s; credential homes need a volume "+
				"of their own, because this node's provisioning identity could reach every object in it",
				h.cfg.FS, g.Name, h.cfg.Group)
		}
	}

	if len(groups) != 1 {
		return fmt.Errorf("ceph: the volume %s does not hold the group %s", h.cfg.FS, h.cfg.Group)
	}

	var ungrouped []json.RawMessage

	out, err = h.cmd(ctx, "fs", "subvolume", "ls", h.cfg.FS)
	if err != nil {
		return fmt.Errorf("ceph: could not list the subvolumes outside a group in %s: %w", h.cfg.FS, err)
	}

	if err := json.Unmarshal(out, &ungrouped); err != nil {
		return fmt.Errorf("ceph: the subvolumes in %s are not what `fs subvolume ls` prints", h.cfg.FS)
	}

	if len(ungrouped) > 0 {
		return fmt.Errorf("ceph: the volume %s holds %d subvolumes outside a group; credential homes need a "+
			"volume of their own", h.cfg.FS, len(ungrouped))
	}

	return nil
}

// minHomesRelease is the oldest Ceph whose volumes module puts a subvolume's group
// in its RADOS namespace: 20.2.0 did and 19.2.3 did not (measured 2026-11-30). Ensure
// refuses a home whose namespace does not, whatever the release says; this says so
// before a workspace asks.
const minHomesRelease = 20

// checkRelease proves every manager runs a release whose volumes module qualifies a
// namespace by its group.
func (h *Homes) checkRelease(ctx context.Context) error {
	out, err := h.cmd(ctx, "versions")
	if err != nil {
		return fmt.Errorf("ceph: could not read the managers' release: %w", err)
	}

	var versions struct {
		Mgr map[string]int `json:"mgr"`
	}
	if err := json.Unmarshal(out, &versions); err != nil || len(versions.Mgr) == 0 {
		return errors.New("ceph: `versions` did not say which release the managers run")
	}

	for v := range versions.Mgr {
		major, ok := releaseMajor(v)
		if !ok {
			return fmt.Errorf("ceph: could not read a manager's release from %q", v)
		}

		if major < minHomesRelease {
			return fmt.Errorf("ceph: a manager runs %s, and credential homes need Ceph %d or later, whose "+
				"volumes module puts each home's group in its RADOS namespace; on an earlier one, another "+
				"group's identity could be given a key to a home", strings.Fields(v)[2], minHomesRelease)
		}
	}

	return nil
}

// releaseMajor reads the major release from `ceph version 20.2.0 (...) tentacle ...`.
func releaseMajor(v string) (int, bool) {
	fields := strings.Fields(v)
	if len(fields) < 3 || fields[0] != "ceph" || fields[1] != "version" {
		return 0, false
	}

	major, _, _ := strings.Cut(fields[2], ".")

	n, err := strconv.Atoi(major)

	return n, err == nil
}

// dataPools reads the volume's data pools.
func (h *Homes) dataPools(ctx context.Context) ([]string, error) {
	data, _, err := h.volumePools(ctx)

	return data, err
}

// volumePools reads the volume's data pools and its metadata pool.
func (h *Homes) volumePools(ctx context.Context) ([]string, string, error) {
	out, err := h.cmd(ctx, "fs", "ls")
	if err != nil {
		return nil, "", fmt.Errorf("ceph: list the volumes: %w", err)
	}

	var volumes []struct {
		Name         string   `json:"name"`
		MetadataPool string   `json:"metadata_pool"`
		DataPools    []string `json:"data_pools"`
	}
	if err := json.Unmarshal(out, &volumes); err != nil {
		return nil, "", errors.New("ceph: the volume list is not what `fs ls` prints")
	}

	for _, v := range volumes {
		if v.Name == h.cfg.FS {
			if len(v.DataPools) == 0 || v.MetadataPool == "" {
				return nil, "", fmt.Errorf("ceph: the volume %s names no data pool or no metadata pool", h.cfg.FS)
			}

			return v.DataPools, v.MetadataPool, nil
		}
	}

	return nil, "", fmt.Errorf("ceph: there is no CephFS volume %s; create it with `ceph fs volume create %s`",
		h.cfg.FS, h.cfg.FS)
}

// OwnerMarker is the pool application key the host role sets on a homes volume's
// pools when it creates the volume, to the group, and that nothing but an
// administrator can set (the provisioning identity is refused, measured).
const OwnerMarker = "billet_homes"

// checkMarked proves every pool of the volume carries billet's marker for this
// group: the positive evidence that the volume was made for these homes, which a
// listing of subvolumes is not (files at a volume's root are in no listing).
func (h *Homes) checkMarked(ctx context.Context) error {
	data, meta, err := h.volumePools(ctx)
	if err != nil {
		return err
	}

	for _, pool := range append(slices.Clone(data), meta) {
		out, err := h.cmd(ctx, "osd", "pool", "application", "get", pool)
		if err != nil {
			return fmt.Errorf("ceph: could not read the applications of %s: %w", pool, err)
		}

		var apps map[string]map[string]string
		if err := json.Unmarshal(out, &apps); err != nil {
			return fmt.Errorf("ceph: the applications of %s are not what `osd pool application get` prints", pool)
		}

		if got := apps["cephfs"][OwnerMarker]; got != h.cfg.Group {
			return fmt.Errorf("ceph: the pool %s of %s is not marked billet's homes volume for group %s (cephfs %s "+
				"is %q); billet's homes need a volume made for them, which the host role marks with `ceph osd pool "+
				"application set %s cephfs %s %s`", pool, h.cfg.FS, h.cfg.Group, OwnerMarker, got, pool, OwnerMarker,
				h.cfg.Group)
		}
	}

	return nil
}

func (h *Homes) poolQuota(ctx context.Context, pool string) (int64, error) {
	out, err := h.cmd(ctx, "osd", "pool", "get-quota", pool)
	if err != nil {
		return 0, fmt.Errorf("ceph: read the quota of %s: %w", pool, err)
	}

	var q struct {
		MaxBytes *int64 `json:"quota_max_bytes"`
	}
	if err := json.Unmarshal(out, &q); err != nil || q.MaxBytes == nil {
		return 0, fmt.Errorf("ceph: the quota of %s is not what `osd pool get-quota` prints", pool)
	}

	return *q.MaxBytes, nil
}

// checkAbsentSubvolume names no home: a home is h and 32 hex digits.
const checkAbsentSubvolume = "billet-check-absent"

// checkNarrow proves the provisioning identity is not an administrator, on both
// sides of its caps: the monitors must refuse it another entity's key and the list
// of every entity, and the manager must refuse it an authorize outside its homes'
// prefix and a listing of every volume (each answered EACCES with these caps,
// 2026-11-30). An identity with `mgr "allow *"` passes the first two and fails the
// last two.
//
// FUNCTIONAL, because the identity cannot read its own caps (its `auth get` names
// only its homes' prefix), so what it can do is asked of the cluster directly.
// Refused is EACCES and nothing else: any other failure could not tell.
func (h *Homes) checkNarrow(ctx context.Context) []error {
	var errs []error

	for _, probe := range []struct {
		what    string
		command []string
	}{
		{"read client.admin's key", []string{"auth", "get", "client.admin"}},
		{"list every entity", []string{"auth", "ls"}},
		// A KEY JUST PAST ITS PREFIX: refused by `entity prefix client.billet-home-
		// <fs>-<group>-`, answered ENOENT by any wider prefix.
		{"read a key outside its homes' prefix", []string{"auth", "get",
			"client." + strings.TrimSuffix(EntityPrefix(h.cfg.FS, h.cfg.Group), "-") + "x-probe"}},
		// A GROUP JUST PAST ITS OWN: refused by `group_name=<group>`, answered ENOENT
		// by caps that name the volume alone.
		{"reach another group", []string{"fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group + "x"}},
		// AN ID OUTSIDE ITS PREFIX, FOR A SUBVOLUME NO HOME IS NAMED: refused (EACCES)
		// by an authorize cap with `auth_id prefix`, and answered ENOENT by one
		// without, which could be made to hand out client.admin's key. Harmless
		// either way, because the subvolume does not exist.
		{"authorize a key outside its homes' prefix", []string{"fs", "subvolume", "authorize", h.cfg.FS,
			checkAbsentSubvolume, "billet-check-probe", "--group_name", h.cfg.Group, "--access_level", "r"}},
		{"list every volume", []string{"fs", "volume", "ls"}},
	} {
		_, err := h.cmd(ctx, probe.command...)

		switch {
		case err == nil:
			// THE ANSWER CARRIED SOMEONE ELSE'S KEY, and it is dropped unread.
			errs = append(errs, fmt.Errorf("ceph: %s can %s, so a node holding it holds every home's key and "+
				"more; give it only the caps `billet check` and the operating page name", h.cfg.User, probe.what))
		case exitedWith(err, exitEACCES):
		default:
			errs = append(errs, fmt.Errorf("ceph: could not tell whether %s can %s: %w", h.cfg.User, probe.what, err))
		}
	}

	return errs
}

// provisioningCommands are the volumes module's commands a node runs: Ensure's,
// Revoke's and Check's, and no other, so it can neither remove a home nor list them.
var provisioningCommands = []string{"fs subvolume create", "fs subvolume info", "fs subvolume authorize",
	"fs subvolume deauthorize", "fs subvolume evict", "fs subvolumegroup getpath"}

// volumeCommands are the listings Check reads to prove the volume is this
// deployment's alone, granted in the volume and no further.
var volumeCommands = []string{"fs subvolumegroup ls", "fs subvolume ls"}

// ProvisioningCaps is the caps the provisioning identity needs and no more, for
// the operating page and the host role: read-only monitors plus `auth get` on its
// homes' keys, the volumes module's commands in its own volume and group, and the
// two listings of the volume Check reads.
//
// AUTHORIZE NAMES ONLY ITS HOMES' KEYS. With `--tenant_id` and
// `--allow-existing-id`, `authorize` adds a subvolume's caps to an entity that
// already exists and prints that entity's key: measured on 20.2.0 (2026-11-30), an
// identity whose authorize cap named only the volume and group was handed
// client.admin's key that way. `auth_id prefix` confines it to client.billet-home-
// <group>-, and an authorize of any other id is refused (EACCES, measured).
func ProvisioningCaps(fs, group string) (string, string) {
	mon := `allow r, allow command "auth get" with entity prefix client.` + EntityPrefix(fs, group)

	grants := make([]string, 0, len(provisioningCommands)+len(volumeCommands))
	for _, c := range provisioningCommands {
		grant := `allow command "` + c + `" with vol_name=` + fs + ` group_name=` + group
		if c == "fs subvolume authorize" {
			grant += ` auth_id prefix ` + EntityPrefix(fs, group)
		}

		grants = append(grants, grant)
	}

	for _, c := range volumeCommands {
		grants = append(grants, `allow command "`+c+`" with vol_name=`+fs)
	}

	return mon, strings.Join(grants, ", ")
}
