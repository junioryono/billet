package config

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// CephHomesConfig is where a workspace owner's credential home lives: a CephFS
// subvolume per owner, in one subvolume group, which the node provisions with an
// identity of its own (ADR-017, #513).
//
// A SUB-BLOCK OF node.ceph, because the cluster is the site's and so is this: the
// monitors and the conf file are the parent's, and only the identity differs. It
// differs ON PURPOSE. The node's rbd identity may clone and map every image in two
// pools; this one may run only the volumes module's subvolume commands in one group,
// and read back the keys it minted there. Neither key can do the other's work, so a
// leak of either is bounded by what that one alone could do.
type CephHomesConfig struct {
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

	// PublicNetwork is the cluster's public network, as IPv4 prefixes: the addresses
	// a guest carrying a home may reach on Ceph's ports, and nothing else internal.
	PublicNetwork []string `yaml:"public_network"`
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
	// MaxCephHomesNames is the most characters node.ceph.homes.fs and group may hold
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
// deployment's node could reach another's homes.
var cephGroupRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.]{0,62}$`)

// normalize trims what billet passes to the ceph client and fills in the defaults.
func (h *CephHomesConfig) normalize() {
	if h == nil {
		return
	}

	h.FS = strings.TrimSpace(h.FS)
	h.Group = strings.TrimSpace(h.Group)
	h.User = strings.TrimSpace(h.User)
	h.KeyringPath = strings.TrimSpace(h.KeyringPath)

	for i := range h.PublicNetwork {
		h.PublicNetwork[i] = strings.TrimSpace(h.PublicNetwork[i])
	}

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

// CheckCephHomes refuses a homes block billet cannot safely act on. rbdUser is the
// parent block's identity, which this one may not share.
//
// EXPORTED AND CALLED FROM BOTH SIDES, as CheckCeph is: the homes client's
// constructor cannot assume its configuration came through Load, and it takes a
// value so a nil cannot read as approval.
func CheckCephHomes(h CephHomesConfig, rbdUser string) []error {
	var errs []error

	for _, f := range []struct{ field, value string }{
		{"fs", h.FS},
		{"group", h.Group},
		{"user", h.User},
		{"keyring_path", h.KeyringPath},
	} {
		if f.value != strings.TrimSpace(f.value) {
			errs = append(errs, fmt.Errorf("node.ceph.homes.%s %q has leading or trailing whitespace; "+
				"billet passes it to the ceph client exactly as written", f.field, f.value))
		}

		if strings.IndexByte(f.value, 0) >= 0 {
			errs = append(errs, fmt.Errorf("node.ceph.homes.%s contains a NUL byte, which cannot be "+
				"passed to a command at all", f.field))
		}
	}

	// THE VOLUME TOO ENDS AT A DASH in a home key's name (client.billet-home-<fs>-
	// <group>-<home>), so it holds none, as a group does not.
	if !cephGroupRe.MatchString(h.FS) {
		errs = append(errs, fmt.Errorf("node.ceph.homes.fs %q is not a volume billet addresses: letters, "+
			"digits and '.', starting with a letter or digit, at most 63, and neither '-' nor '_', which end "+
			"the volume in a home key's name", h.FS))
	}

	if h.Group == "" {
		errs = append(errs, errors.New("node.ceph.homes.group is required: one subvolume group per "+
			"deployment, which the provisioning identity's caps name, so two deployments on one cluster "+
			"never provision each other's homes"))
	} else if !cephGroupRe.MatchString(h.Group) {
		errs = append(errs, fmt.Errorf("node.ceph.homes.group %q is not a group billet addresses: letters, "+
			"digits and '.', starting with a letter or digit, at most 63, and neither '-' nor '_', which end "+
			"the group in a home key's name and in its RADOS namespace", h.Group))
	}

	// A HOME KEY'S NAME IS ONE TOKEN OF A KERNEL MOUNT'S SOURCE, at most 128 characters
	// (agentauth's rule), and it is billet-home-<fs>-<group>-h<32 hex>-<32 hex compute>: 80
	// characters around the two, so the two together hold at most 48. Past that, every
	// home's key would be authorized and then refused before any guest could mount it.
	if len(h.FS)+len(h.Group) > MaxCephHomesNames {
		errs = append(errs, fmt.Errorf("node.ceph.homes.fs and group are %d characters together, more than the %d "+
			"a home key's name leaves them", len(h.FS)+len(h.Group), MaxCephHomesNames))
	}

	errs = append(errs, checkHomesUser(h.User, rbdUser)...)
	errs = append(errs, checkCephPath("homes.keyring_path", h.KeyringPath)...)

	if h.Size < MinCephHomeSize {
		errs = append(errs, fmt.Errorf("node.ceph.homes.size is %s; a home under %s cannot hold an "+
			"agent's own login and session files", h.Size, MinCephHomeSize))
	}

	if _, err := CephPublicNetwork(h.PublicNetwork); err != nil {
		errs = append(errs, err)
	}

	return errs
}

// checkHomesUser refuses a provisioning identity that is not one of its own.
func checkHomesUser(user, rbdUser string) []error {
	switch {
	case user == "" || user == "admin":
		return []error{fmt.Errorf("node.ceph.homes.user is %q: the identity that provisions homes "+
			"is a narrow one of its own, never the administrator, which could read every home's key "+
			"and delete the volume", user)}
	case strings.HasPrefix(user, "client."):
		return []error{fmt.Errorf("node.ceph.homes.user %q carries the `client.` prefix, which the "+
			"ceph client adds itself", user)}
	case user == rbdUser:
		return []error{fmt.Errorf("node.ceph.homes.user is %q, the same identity as node.ceph.user: "+
			"the two keys stay apart, so neither can do the other's work", user)}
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
