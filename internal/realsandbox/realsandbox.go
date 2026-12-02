package realsandbox

import (
	"regexp"
	"strings"
)

// The environment the outer run gives the inner one.
const (
	// EnvName names the sandbox the process runs in; set only by Enter's outer run.
	EnvName = "BILLET_TEST_SANDBOX"
	// EnvBridge is the sandbox's bridge.
	EnvBridge = "BILLET_TEST_SANDBOX_BRIDGE"
	// EnvRBD is the rbd the sandbox runs in the host's network namespace.
	EnvRBD = "BILLET_TEST_SANDBOX_RBD"
	// EnvChrootBase carries the sandbox's own chroot base to the inner run; EnvJailUIDMin
	// chooses the first of its jail uids, for a host whose nodes use ranges near the
	// sandbox's default.
	EnvChrootBase = "BILLET_TEST_CHROOT_BASE"
	EnvJailUIDMin = "BILLET_TEST_JAIL_UID_MIN"
	// EnvTag fixes the sandbox's tag (six hex digits), so its bridge, bst<tag>, is known
	// before it is made: what the host role's guard is rendered for (EnvGuard).
	EnvTag = "BILLET_TEST_SANDBOX_TAG"
	// EnvGuard names the host role's guard (network.nft.j2) rendered for the sandbox's
	// bridge, loaded inside the sandbox in place of the minimal one: what a test of a
	// workspace's home needs, its storage network guarded as a deployment's is
	// (EnvCephFSNetwork). Never loaded into the host's namespace.
	EnvGuard = "BILLET_TEST_SANDBOX_GUARD"
	// EnvCephFSNetwork is the storage network a test of homes reaches; a sandbox for
	// one refuses to build without EnvGuard.
	EnvCephFSNetwork = "BILLET_TEST_CEPHFS_NETWORK"
)

// Defaults for a sandbox's chroot base and its jail uids: apart from a production
// node's defaults (/srv/jailer, 900000 and 1024 of them). The chroot base is the prefix
// and the sandbox's tag, so two sandboxes never share a jail's inventory, and short: a
// longer one puts a jail's API socket past sun_path's 108 bytes.
const (
	DefaultChrootPrefix = "/srv/j"
	DefaultJailUIDMin   = 960000
	DefaultJailUIDCount = 64
)

// Sandbox is what a test inside a sandbox runs with.
type Sandbox struct {
	// Name is the network namespace, and Bridge its bridge, whose dnsmasq answers DHCP.
	Name, Bridge string
	// RBD is the rbd to run: the host's, in the host's network namespace.
	RBD string
	// ChrootBase, JailUIDMin and JailUIDCount are the jails' own.
	ChrootBase               string
	JailUIDMin, JailUIDCount int
}

// runPattern is -test.run's pattern for exactly the test named name, its subtests'
// levels each anchored.
func runPattern(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}

	return strings.Join(parts, "/")
}
