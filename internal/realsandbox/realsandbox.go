package realsandbox

import (
	"net/netip"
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
	// EnvResult names the file the inner run records its test's outcome in, which the
	// outer run reads once it has ended (resultPass, resultFail, resultSkip).
	EnvResult = "BILLET_TEST_SANDBOX_RESULT"
)

// The outcomes an inner run records.
const (
	resultPass = "pass"
	resultFail = "fail"
	resultSkip = "skip"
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

// Tag is the six hex digits the sandbox's names carry, for a test to name what it makes
// inside it apart from another sandbox's.
func (s Sandbox) Tag() string {
	return strings.TrimPrefix(s.Name, "billet-selftest-")
}

// outerRun is what Enter answers in the outer run, whose caller must return at once. A
// caller that went on anyway is held up at its first use: every value is one no host or
// config accepts, and none is a zero a config would default to production's (a bridge too
// long for the kernel, a chroot base under /proc, where nothing can be made, no rbd, and
// a jail-uid range the config refuses).
var outerRun = Sandbox{
	Name: "realsandbox-outer-run", Bridge: "realsandbox-outer-run", RBD: "/proc/realsandbox-outer-run/rbd",
	ChrootBase: "/proc/realsandbox-outer-run", JailUIDMin: -1, JailUIDCount: -1,
}

// overlappingRoute is the first line of listing, `ip -4 -o route show table all`, whose
// destination overlaps the /30 holding hostEnd, or that cannot be read as one: an uplink
// there would take traffic the host routes elsewhere, a tunnel's or another table's. A
// default route overlaps everything and is what the uplink's own traffic leaves by, so it is
// passed over.
func overlappingRoute(listing, hostEnd string) string {
	addr, err := netip.ParseAddr(hostEnd)
	if err != nil {
		return "the uplink's own address " + hostEnd
	}

	uplink := netip.PrefixFrom(addr, 30).Masked()

	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		dest := fields[0]

		switch dest {
		case "unicast", "local", "broadcast", "multicast", "anycast", "blackhole", "unreachable", "prohibit",
			"throw", "nat":
			if len(fields) < 2 {
				return line
			}

			dest = fields[1]
		}

		if dest == "default" {
			continue
		}

		if !strings.Contains(dest, "/") {
			dest += "/32"
		}

		p, err := netip.ParsePrefix(dest)
		if err != nil {
			return line
		}

		if p.Bits() > 0 && p.Overlaps(uplink) {
			return line
		}
	}

	return ""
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

// innerPattern is the inner run's -test.run: exactly the test named name, and below its
// levels whatever levels the outer run's own pattern, outer, gave, so a run that selected
// one subtest runs that one inside too.
func innerPattern(name, outer string) string {
	pattern := runPattern(name)

	levels := splitLevels(outer)
	if depth := strings.Count(name, "/") + 1; len(levels) > depth {
		pattern += "/" + strings.Join(levels[depth:], "/")
	}

	return pattern
}

// splitLevels splits a -test.run pattern into its levels as the testing package's own
// splitter does (testing/match.go): at each slash outside brackets and parentheses, a
// backslash taking the byte after it. A pattern with a bar at its top level is an
// alternation of whole patterns, whose levels are not one list, so it gives none: the inner
// run then runs every subtest of the test, as it did before levels were carried.
func splitLevels(pattern string) []string {
	if pattern == "" {
		return nil
	}

	var levels []string

	brackets, parens := 0, 0

	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '[':
			brackets++
		case ']':
			if brackets--; brackets < 0 {
				brackets = 0
			}
		case '(':
			if brackets == 0 {
				parens++
			}
		case ')':
			if brackets == 0 {
				parens--
			}
		case '\\':
			i++
		case '/':
			if brackets == 0 && parens == 0 {
				levels = append(levels, pattern[:i])
				pattern = pattern[i+1:]
				i = 0

				continue
			}
		case '|':
			if brackets == 0 && parens == 0 {
				return nil
			}
		}

		i++
	}

	return append(levels, pattern)
}
