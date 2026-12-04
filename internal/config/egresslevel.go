package config

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
)

// EgressLevel is how far a workspace reaches (#1320), as a workspace's network names it and
// as server.workspaces.network bounds it: none < limited < full.
//
//   - none: GitHub's runner endpoints, the node's own services, and the hosts of the coding
//     agents its golden carries (AgentHosts) unless they are omitted.
//   - limited: those, its own allow list, and with package_managers the hosts of the package
//     managers and runtimes a build reaches (PackageHosts).
//   - full: every public destination (workspacenet.PublicRanges): every IPv4 address but the
//     internal ranges, IANA's special-purpose ranges and the host's own networks.
//
// Whatever the level, an internal range, the host, its LAN, its other guests and IPv6 are
// refused, an outside resolver is refused, and the guest's names are recorded.
type EgressLevel string

// The levels. The empty level is a network written before levels were (#1320): limited,
// with only its own list, and read so forever; a level is written only where it was named.
const (
	EgressNone    EgressLevel = "none"
	EgressLimited EgressLevel = "limited"
	EgressFull    EgressLevel = "full"
)

// Effective is l as it reaches: the empty level is limited.
func (l EgressLevel) Effective() EgressLevel {
	if l == "" {
		return EgressLimited
	}

	return l
}

// rank orders the levels; zero for one that is none of them.
func (l EgressLevel) rank() int {
	switch l.Effective() {
	case EgressNone:
		return 1
	case EgressLimited:
		return 2
	case EgressFull:
		return 3
	default:
		return 0
	}
}

// Valid reports whether l is a level, the empty one among them.
func (l EgressLevel) Valid() bool { return l.rank() != 0 }

// Within reports whether l reaches no further than ceiling does.
func (l EgressLevel) Within(ceiling EgressLevel) bool {
	return l.Valid() && ceiling.Valid() && l.rank() <= ceiling.rank()
}

// CheckWorkspaceEgress refuses a workspace's egress admitted now (the configuration's, a
// golden's declared default, a create's or a fork's) that its node could not apply with the
// hosts billet adds, or that names what it cannot mean: a level that is none of none, limited
// and full; an allow list under none or full, which take none; package_managers under none or
// full, which is limited's; and a list past MaxWorkspaceEgressEntries, less PackageHostsReserve
// when package_managers adds the package managers' hosts, saying how much room is left. Then
// what CheckWorkspaceNetworkWithin refuses of its entries and ports. where names the block.
func CheckWorkspaceEgress(where string, level EgressLevel, packages bool, allow []string, ports []uint16) []error {
	if errs := checkEgressLevel(where, level, packages, allow); len(errs) > 0 {
		return errs
	}

	bound := MaxWorkspaceEgressEntries
	if packages {
		bound -= PackageHostsReserve
	}

	if len(allow) > bound {
		return []error{fmt.Errorf("%s.egress.allow has %d entries, over the %d a workspace may have%s: %d of the "+
			"%d its node applies are kept for the hosts billet adds (coding agents' %d%s); narrow it, for example "+
			"with a wildcard", where, len(allow), bound, packagesClause(packages), MaxEgressEntries-bound,
			MaxEgressEntries, AgentHostsReserve, packagesReserveClause(packages))}
	}

	return CheckWorkspaceNetworkWithin(where, allow, ports, bound)
}

// CheckRecordedWorkspaceEgress is CheckWorkspaceEgress for an egress read back from the
// ledger, which an earlier billet admitted: its level's rules, and its list held to the
// MaxEgressEntries a node applies, so it still reads; whether its start fits the hosts billet
// adds is workspace.Network.Effective's to say.
func CheckRecordedWorkspaceEgress(where string, level EgressLevel, packages bool, allow []string,
	ports []uint16,
) []error {
	if errs := checkEgressLevel(where, level, packages, allow); len(errs) > 0 {
		return errs
	}

	return CheckWorkspaceNetworkWithin(where, allow, ports, MaxEgressEntries)
}

func checkEgressLevel(where string, level EgressLevel, packages bool, allow []string) []error {
	var errs []error

	switch {
	case !level.Valid():
		errs = append(errs, fmt.Errorf("%s.egress.level is %s, and is none, limited or full", where,
			boundedQuote(string(level))))
	case level.Effective() != EgressLimited && len(allow) > 0:
		errs = append(errs, fmt.Errorf("%s.egress.allow lists %d entries, and level %s takes no list: use level "+
			"limited for a list, or no allow", where, len(allow), level))
	}

	if packages && level.Valid() && level.Effective() != EgressLimited {
		errs = append(errs, fmt.Errorf("%s.egress.package_managers is level limited's, and level %s takes none: "+
			"none reaches no package manager, and full reaches every one", where, level))
	}

	return errs
}

func packagesClause(packages bool) string {
	if packages {
		return " with package_managers"
	}

	return ""
}

func packagesReserveClause(packages bool) string {
	if packages {
		return fmt.Sprintf(", package managers' %d", PackageHostsReserve)
	}

	return ""
}

// MaxEgressDeny bounds server.workspaces.network.egress.deny (egress.MaxDeny holds the same).
const MaxEgressDeny = 64

// CheckEgressDeny refuses a deny list a node could not apply: more than MaxEgressDeny entries,
// an entry that is not an IPv4 network written with no host bits, or one named twice.
func CheckEgressDeny(where string, deny []string) []error {
	if len(deny) > MaxEgressDeny {
		return []error{fmt.Errorf("%s.egress.deny has %d networks, over the %d it may have", where, len(deny),
			MaxEgressDeny)}
	}

	var errs []error

	for i, raw := range deny {
		p, err := netip.ParsePrefix(raw)

		switch {
		case err != nil || !p.Addr().Is4():
			errs = append(errs, fmt.Errorf("%s.egress.deny's %s is not an IPv4 network such as 203.0.113.7/32",
				where, boundedQuote(raw)))
		case p.Masked() != p:
			errs = append(errs, fmt.Errorf("%s.egress.deny's %s has host bits set; write %s", where, boundedQuote(raw),
				p.Masked()))
		case slices.Contains(deny[:i], raw):
			errs = append(errs, fmt.Errorf("%s.egress.deny names %s twice", where, boundedQuote(raw)))
		}
	}

	return errs
}

// boundedQuote is raw quoted, cut short past 64 bytes: a refusal's words stay as short as the
// thing they name, whoever wrote it.
func boundedQuote(raw string) string {
	if len(raw) > 64 {
		return fmt.Sprintf("%q…", raw[:64])
	}

	return fmt.Sprintf("%q", raw)
}

// errNoEgressLevel is a level written as something that is no string.
var errNoEgressLevel = errors.New("network.egress.level must be none, limited or full")
