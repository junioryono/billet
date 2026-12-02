package config

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
)

// CephHomesConfig is what a workspace node needs to carry its guests to their owners'
// credential homes on CephFS (ADR-017, #513, #1157): the cluster's public network, which
// a guest carrying a home may reach and the host's guard admits by its mark.
//
// THE NODE PROVISIONS NOTHING. The control plane holds the identity that provisions homes
// (server.workspaces.homes.cephfs) and hands a node only the one key its workspace's guest
// mounts its owner's home with, so no node holds what could create, read or revoke
// another owner's home. A sub-block of node.ceph because the reach is the site's.
type CephHomesConfig struct {
	// PublicNetwork is the cluster's public network, as IPv4 prefixes: the addresses
	// a guest carrying a home may reach on Ceph's ports, and nothing else internal. A
	// home whose monitors are outside it is refused.
	PublicNetwork []string `yaml:"public_network"`
}

// CephFSHomesConfig is where a deployment's workspace owners' credential homes live on
// CephFS, and the identity the control plane provisions them with
// (server.workspaces.homes.cephfs, #513, #1157): a subvolume per owner in one subvolume
// group, and a key per workspace compute that may mount it and nothing else.
//
// THE CONTROL PLANE PROVISIONS, NEVER A NODE: the identity here may create a home and
// authorize, read back and revoke its keys, so it lives on the controller's host alone,
// and a node is handed only the key its compute's guest mounts with.
//
// ITS OWN IDENTITY, ON PURPOSE. A node's rbd identity may clone and map every image in
// two pools; this one may run only the volumes module's subvolume commands in one group,
// and read back the keys it minted there. Neither key can do the other's work, so a leak
// of either is bounded by what that one alone could do.
type CephFSHomesConfig struct {
	// ConfPath is the ceph.conf naming the homes cluster's monitors. Empty means Ceph's
	// own search path, which finds /etc/ceph/ceph.conf.
	ConfPath string `yaml:"conf_path,omitempty"`

	// FS is the CephFS volume the homes live in: ONE PER DEPLOYMENT, holding this
	// deployment's group and nothing else, which billet check and every Ensure prove.
	FS string `yaml:"fs"`

	// Group is the subvolume group holding this deployment's homes, and is
	// required. ONE GROUP PER DEPLOYMENT on a shared cluster: the provisioning
	// identity's caps name the group, so two deployments in one group could
	// provision each other's homes, which is why no default is guessed for it.
	Group string `yaml:"group"`

	// User is the provisioning identity, WITHOUT the `client.` prefix. Its default
	// is billet-homes-<fs>-<group>, one per volume and group: two deployments naming
	// one identity would have the second refused by its converge (other caps) or
	// handed the first's key.
	User string `yaml:"user,omitempty"`

	// KeyringPath holds that identity's secret. Empty means Ceph's own search path,
	// which finds /etc/ceph/ceph.client.<user>.keyring.
	KeyringPath string `yaml:"keyring_path,omitempty"`

	// Size is each home's quota. THE FILESYSTEM'S LIMIT, NOT THE STORAGE'S: a CephFS
	// quota is enforced by the client, and a home's client is guest root holding RADOS
	// write access to its own namespace, which writes past it (measured 2026-11-30 on
	// 19.2.3 and 20.2.0). What bounds a home's storage is the homes data pool's quota,
	// which `billet check` requires.
	Size ByteSize `yaml:"size,omitempty"`
}

const (
	// DefaultCephHomesUser is the start of the provisioning identity's name when the
	// config names none; DefaultHomesUser gives the whole name.
	DefaultCephHomesUser = "billet-homes"
	// DefaultCephHomeSize is a home's quota when the config names none: an agent's
	// login and its session state, not a checkout.
	DefaultCephHomeSize = 1 * GiB
	// MinCephHomeSize is the smallest quota accepted, under which an agent's own
	// session files would not fit.
	MinCephHomeSize = 64 * MiB
	// minCephPublicPrefix is the broadest prefix public_network accepts.
	minCephPublicPrefix = 8
	// MaxCephHomesNames is the most characters server.workspaces.homes.cephfs.fs and group may hold
	// together: a home key's name, billet-home-<fs>-<group>-h<32 hex>-<32 hex>, is one token
	// of at most 128 in the guest's mount source.
	MaxCephHomesNames = 128 - 80
)

// cephGroupRe is a group name: letters, digits and '.', and neither '-' nor '_'.
//
// EACH OF THE TWO ENDS THE GROUP IN A NAME THAT ISOLATES IT. A home's key is
// client.billet-home-<group>-<home>, and the provisioning identity may read back the
// keys under client.billet-home-<group>-, a string prefix: were '-' allowed, group
// `billet`'s prefix would be a prefix of every key in group `billet-prod`. And a
// home's RADOS namespace is fsvolumens__<group>_<home>: were '_' allowed, group `a`
// with home `b_x` and group `a_b` with home `x` would share one. Either way one
// deployment's provisioning identity could reach another's homes.
var cephGroupRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.]{0,62}$`)

// normalize trims what billet writes into a guest's rules.
func (h *CephHomesConfig) normalize() {
	if h == nil {
		return
	}

	for i := range h.PublicNetwork {
		h.PublicNetwork[i] = strings.TrimSpace(h.PublicNetwork[i])
	}
}

// normalize trims what billet passes to the ceph client and fills in the defaults.
func (h *CephFSHomesConfig) normalize() {
	if h == nil {
		return
	}

	h.ConfPath = strings.TrimSpace(h.ConfPath)
	h.FS = strings.TrimSpace(h.FS)
	h.Group = strings.TrimSpace(h.Group)
	h.User = strings.TrimSpace(h.User)
	h.KeyringPath = strings.TrimSpace(h.KeyringPath)

	if h.User == "" {
		h.User = DefaultHomesUser(h.FS, h.Group)
	}

	if h.Size == 0 {
		h.Size = DefaultCephHomeSize
	}
}

// DefaultHomesUser is the provisioning identity of a volume's group when the
// config names none: billet-homes-<fs>-<group>, so no two deployments share one.
func DefaultHomesUser(fs, group string) string {
	return DefaultCephHomesUser + "-" + fs + "-" + group
}

// CheckCephHomes refuses a node's homes block billet cannot safely act on: a public
// network it could not open to a guest.
func CheckCephHomes(h CephHomesConfig) []error {
	if _, err := CephPublicNetwork(h.PublicNetwork); err != nil {
		return []error{err}
	}

	return nil
}

// cephFSHomesField is where the control plane's CephFS homes block is written.
const cephFSHomesField = "server.workspaces.homes.cephfs"

// CheckCephFSHomes refuses a control plane's CephFS homes block billet cannot safely act
// on. rbdUser is a node's rbd identity in the same file, "" for none, which this one may
// not share.
//
// EXPORTED AND CALLED FROM BOTH SIDES, as CheckCeph is: the homes client's
// constructor cannot assume its configuration came through Load, and it takes a
// value so a nil cannot read as approval.
func CheckCephFSHomes(h CephFSHomesConfig, rbdUser string) []error {
	var errs []error

	for _, f := range []struct{ field, value string }{
		{"conf_path", h.ConfPath},
		{"fs", h.FS},
		{"group", h.Group},
		{"user", h.User},
		{"keyring_path", h.KeyringPath},
	} {
		if f.value != strings.TrimSpace(f.value) {
			errs = append(errs, fmt.Errorf("%s.%s %q has leading or trailing whitespace; billet passes it to the "+
				"ceph client exactly as written", cephFSHomesField, f.field, f.value))
		}

		if strings.IndexByte(f.value, 0) >= 0 {
			errs = append(errs, fmt.Errorf("%s.%s contains a NUL byte, which cannot be passed to a command at all",
				cephFSHomesField, f.field))
		}
	}

	// THE VOLUME TOO ENDS AT A DASH in a home key's name (client.billet-home-<fs>-
	// <group>-<home>), so it holds none, as a group does not.
	if !cephGroupRe.MatchString(h.FS) {
		errs = append(errs, fmt.Errorf("%s.fs %q is not a volume billet addresses: letters, digits and '.', "+
			"starting with a letter or digit, at most 63, and neither '-' nor '_', which end the volume in a home "+
			"key's name", cephFSHomesField, h.FS))
	}

	if h.Group == "" {
		errs = append(errs, fmt.Errorf("%s.group is required: one subvolume group per deployment, which the "+
			"provisioning identity's caps name, so two deployments on one cluster never provision each other's "+
			"homes", cephFSHomesField))
	} else if !cephGroupRe.MatchString(h.Group) {
		errs = append(errs, fmt.Errorf("%s.group %q is not a group billet addresses: letters, digits and '.', "+
			"starting with a letter or digit, at most 63, and neither '-' nor '_', which end the group in a home "+
			"key's name and in its RADOS namespace", cephFSHomesField, h.Group))
	}

	// A HOME KEY'S NAME IS ONE TOKEN OF A KERNEL MOUNT'S SOURCE, at most 128 characters
	// (agentauth's rule), and it is billet-home-<fs>-<group>-h<32 hex>-<32 hex compute>: 80
	// characters around the two, so the two together hold at most 48. Past that, every
	// home's key would be authorized and then refused before any guest could mount it.
	if len(h.FS)+len(h.Group) > MaxCephHomesNames {
		errs = append(errs, fmt.Errorf("%s.fs and group are %d characters together, more than the %d a home "+
			"key's name leaves them", cephFSHomesField, len(h.FS)+len(h.Group), MaxCephHomesNames))
	}

	errs = append(errs, checkHomesUser(h.User, rbdUser)...)

	// A CONTROL PLANE IS A SERVICE TOO, whose working directory is not where the file was
	// written, so a relative path is found by hand and missing in production.
	for _, f := range []struct{ field, value string }{{"conf_path", h.ConfPath}, {"keyring_path", h.KeyringPath}} {
		if f.value != "" && !filepath.IsAbs(f.value) {
			errs = append(errs, fmt.Errorf("%s.%s %q is relative; a control plane runs as a service, whose "+
				"working directory is not where you wrote this file", cephFSHomesField, f.field, f.value))
		}
	}

	if h.Size < MinCephHomeSize {
		errs = append(errs, fmt.Errorf("%s.size is %s; a home under %s cannot hold an agent's own login and "+
			"session files", cephFSHomesField, h.Size, MinCephHomeSize))
	}

	return errs
}

// checkHomesUser refuses a provisioning identity that is not one of its own.
func checkHomesUser(user, rbdUser string) []error {
	switch {
	case user == "" || user == "admin":
		return []error{fmt.Errorf("%s.user is %q: the identity that provisions homes is a narrow one of its "+
			"own, never the administrator, which could read every home's key and delete the volume",
			cephFSHomesField, user)}
	case strings.HasPrefix(user, "client."):
		return []error{fmt.Errorf("%s.user %q carries the `client.` prefix, which the ceph client adds itself",
			cephFSHomesField, user)}
	case rbdUser != "" && user == rbdUser:
		return []error{fmt.Errorf("%s.user is %q, the same identity as node.ceph.user: the two keys stay apart, "+
			"so neither can do the other's work", cephFSHomesField, user)}
	}

	return nil
}

// CephPublicNetwork parses public_network into the prefixes a guest carrying a
// home may reach, refusing what it cannot use.
//
// IPv4 ONLY, because a guest's network is (egress drops a guest's IPv6). A prefix
// with host bits set is refused rather than masked: `10.0.0.5/16` is either a typo
// for a /32 or for the network, and guessing opens the wrong one. And none broader
// than a /8: the allowance opens Ceph's ports on every address it covers, so a
// prefix that broad opens them on everything internal the guest is otherwise denied.
func CephPublicNetwork(entries []string) ([]netip.Prefix, error) {
	if len(entries) == 0 {
		return nil, errors.New("node.ceph.homes.public_network is required: a guest reaches its " +
			"home's monitors, MDS and OSDs on these prefixes and is denied every other internal " +
			"address, so with none it could never mount its home")
	}

	out := make([]netip.Prefix, 0, len(entries))

	for _, raw := range entries {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("node.ceph.homes.public_network entry %q is not a prefix such as "+
				"10.0.0.0/24", raw)
		}

		switch {
		case !p.Addr().Is4():
			return nil, fmt.Errorf("node.ceph.homes.public_network entry %q is not IPv4; a guest's "+
				"network is IPv4 only", raw)
		case p != p.Masked():
			return nil, fmt.Errorf("node.ceph.homes.public_network entry %q has host bits set; write "+
				"the network (%s) or the one address (%s/32)", raw, p.Masked(), p.Addr())
		case p.Bits() < minCephPublicPrefix:
			return nil, fmt.Errorf("node.ceph.homes.public_network entry %q is broader than a /%d: "+
				"Ceph's ports would open on every internal address it covers", raw, minCephPublicPrefix)
		}

		out = append(out, p)
	}

	return out, nil
}
