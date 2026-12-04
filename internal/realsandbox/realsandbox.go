package realsandbox

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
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
	// outer run reads once it has ended (resultPass, resultFail, resultSkip). Only Enter's
	// outer run sets it, so a test that enters runs only in a sandbox its own outer run built,
	// never in a held one, whose guard it would drop and replace.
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

// innerSetup is the shell a sandbox's runs start in, its name first: cgroup2 mounted again,
// which the jailer needs and `ip netns exec`'s fresh sysfs hides, and a /run/netns of its own:
// a tmpfs on the sandbox's staging directory (stagePrefix) holding a bind of the sandbox's pin,
// bound recursively over /run/netns, so the pin is there and no other run's name is, then the
// command. verified refuses a run whose /run/netns is still the host's.
const innerSetup = `mount -t cgroup2 cgroup2 /sys/fs/cgroup && n=$1 && shift && s=` + stagePrefix + `$n &&
mount -t tmpfs -o mode=0755 realsandbox-netns "$s" && : > "$s/$n" &&
mount --bind "/run/netns/$n" "$s/$n" && mount --rbind "$s" /run/netns && exec "$@"`

// stagePrefix is where each sandbox's staging directory is, named for it: made by its build,
// mounted over only in its runs' own mount namespaces, removed by its teardown; apart from the
// package's own /run/billet.
const stagePrefix = "/run/billet-selftest/"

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
// levels whatever the outer run's own pattern, outer, selected there, so a run that selected
// one subtest runs that one inside too. Each alternative of outer that matches the test's own
// levels gives its levels past them; one that matches and gives none selects every subtest.
func innerPattern(name, outer string) string {
	anchored := runPattern(name)
	names := strings.Split(name, "/")

	var suffixes []string

	for _, alt := range splitTop(outer, '|') {
		levels := splitTop(alt, '/')

		matches := true

		for i := 0; matches && i < len(levels) && i < len(names); i++ {
			re, err := regexp.Compile(rewriteLevel(levels[i]))
			matches = err == nil && re.MatchString(names[i])
		}

		switch {
		case !matches:
			continue
		case len(levels) <= len(names):
			return anchored
		default:
			suffixes = append(suffixes, anchored+"/"+strings.Join(levels[len(names):], "/"))
		}
	}

	if len(suffixes) == 0 {
		return anchored
	}

	return strings.Join(suffixes, "|")
}

// rewriteLevel is a pattern's level as the testing package rewrites it before matching
// (testing/match.go's rewrite): each space a '_', each unprintable rune quoted.
func rewriteLevel(s string) string {
	var b []byte

	for _, r := range s {
		switch {
		case isTestingSpace(r):
			b = append(b, '_')
		case !strconv.IsPrint(r):
			q := strconv.QuoteRune(r)
			b = append(b, q[1:len(q)-1]...)
		default:
			b = append(b, string(r)...)
		}
	}

	return string(b)
}

// isTestingSpace is the testing package's own set of spaces, not Unicode's Z class.
func isTestingSpace(r rune) bool {
	switch {
	case r < 0x2000:
		return r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r' || r == ' ' || r == 0x85 || r == 0xA0 ||
			r == 0x1680
	case r <= 0x200a:
		return true
	}

	return r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
}

// readOutcome is the outcome an inner run recorded, from its record and the error its read
// gave: resultPass or resultSkip, and an error for anything else (none recorded, a failure,
// or something this package never writes).
func readOutcome(raw []byte, readErr error) (string, error) {
	if readErr != nil {
		return "", fmt.Errorf("recorded no outcome (%w), so it is not known to have run", readErr)
	}

	switch outcome := string(raw); outcome {
	case resultPass, resultSkip:
		return outcome, nil
	case resultFail:
		return "", errors.New("recorded a failure")
	default:
		return "", fmt.Errorf("recorded %q, no outcome this package writes", outcome)
	}
}

// splitTop splits a -test.run pattern at each sep outside brackets and parentheses, a
// backslash taking the byte after it, as the testing package's own splitter does
// (testing/match.go): at '|' into its alternatives, and an alternative at '/' into its levels.
// An empty pattern has none.
func splitTop(pattern string, sep byte) []string {
	if pattern == "" {
		return nil
	}

	var parts []string

	brackets, parens := 0, 0

	for i := 0; i < len(pattern); {
		switch c := pattern[i]; {
		case c == '[':
			brackets++
		case c == ']':
			brackets--
			if brackets < 0 {
				brackets = 0
			}
		case c == '(':
			if brackets == 0 {
				parens++
			}
		case c == ')':
			if brackets == 0 {
				parens--
			}
		case c == '\\':
			i++
		case c == sep && brackets == 0 && parens == 0:
			parts = append(parts, pattern[:i])
			pattern = pattern[i+1:]
			i = 0

			continue
		}

		i++
	}

	return append(parts, pattern)
}
