package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/config"
)

// Network is what a workspace's guest may reach and what may reach it (ADR-017,
// #976): its egress level and allowlist, in a tier's grammar, and the preview ports the
// relay may open a connection to. Recorded on the workspace when it is created, carried to
// its node on every launch, and enforced there (#510).
type Network struct {
	Allow        []string `json:"allow"`
	PreviewPorts []uint16 `json:"preview_ports"`
	// Level is how far it reaches (#1320); empty is limited, a network recorded before
	// levels were, and is written only where it was named.
	Level config.EgressLevel `json:"level,omitempty"`
	// PackageManagers adds the package managers' hosts (config.PackageHosts) to a limited
	// network's list at each start.
	PackageManagers bool `json:"package_managers,omitempty"`
}

// ErrNoNetwork is a workspace recorded with no network: one from before it was
// recorded (migration 91), which no node is asked to launch, since a workspace's
// egress is always a list.
var ErrNoNetwork = errors.New("the workspace records no network")

// Check refuses a network admitted now as a workspace's that its node could not apply
// with the hosts billet adds, or whose level says what it cannot mean
// (config.CheckWorkspaceEgress).
func (n Network) Check() error {
	return errors.Join(config.CheckWorkspaceEgress("the workspace's network", n.Level, n.PackageManagers, n.Allow,
		n.PreviewPorts)...)
}

// checkRecorded is Check for a network the ledger recorded, held to the
// config.MaxEgressEntries an earlier billet admitted it within, so a workspace recorded
// before room was kept for the hosts billet adds still reads; whether its start fits
// them is Effective's to say.
func (n Network) checkRecorded() error {
	return errors.Join(config.CheckRecordedWorkspaceEgress("the workspace's network", n.Level, n.PackageManagers,
		n.Allow, n.PreviewPorts)...)
}

// Within refuses a network that reaches anything ceiling does not: a level past ceiling's,
// the package managers' hosts where ceiling adds none, an entry no entry of ceiling covers
// (under a full ceiling every one is), or a preview port ceiling does not name.
func (n Network) Within(ceiling Network) error {
	// A NETWORK WRITTEN BEFORE LEVELS WITH AN EMPTY LIST REACHES WHAT NONE DOES, and stays within
	// a none ceiling; one that names its level is held to it as named.
	legacyNothing := n.Level == "" && len(n.Allow) == 0 && !n.PackageManagers

	if !n.Level.Within(ceiling.Level) && (!legacyNothing || !ceiling.Level.Valid()) {
		return fmt.Errorf("level %s reaches further than server.workspaces.network.egress's level %s",
			n.Level.Effective(), ceiling.Level.Effective())
	}

	full := ceiling.Level.Effective() == config.EgressFull

	if n.PackageManagers && !ceiling.PackageManagers && !full {
		return errors.New("package_managers adds the package managers' hosts, and server.workspaces.network.egress " +
			"adds none")
	}

	if full {
		return n.portsWithin(ceiling)
	}

	parsed := make([]config.EgressEntry, 0, len(ceiling.Allow))

	for _, raw := range ceiling.Allow {
		entry, err := config.ParseEgressEntry(raw)
		if err != nil {
			return fmt.Errorf("the configured network: %w", err)
		}

		parsed = append(parsed, entry)
	}

	for _, raw := range n.Allow {
		entry, err := config.ParseEgressEntry(raw)
		if err != nil {
			return err
		}

		if !slices.ContainsFunc(parsed, func(c config.EgressEntry) bool { return c.Covers(entry) }) {
			return fmt.Errorf("%q reaches what server.workspaces.network.egress does not", raw)
		}
	}

	return n.portsWithin(ceiling)
}

// BuildWithin refuses an application's build (#518) that reaches anything ceiling does not:
// its own list as Within holds a workspace's, and each registry it names (#1513), every one of
// whose hosts must be covered as a listed host is, unless ceiling is full, which covers every
// one, or adds the package managers' hosts and they hold each of the registry's
// (config.RegistryCoveredByPackageHosts), which the operator allowed already. A refusal names
// the registry and the host.
//
// THE PACKAGE MANAGERS' COVER IS NOT A BUILD'S WHERE THE OPERATOR DENIES ANY NETWORK (denied):
// a workspace given those hosts is refused the deny list in its own namespace, and a build's
// guest is on its node's bridge, where it is not (#1454), so there its registries are held to
// the list the operator writes, as every name a build lists is.
func BuildWithin(egress []string, registries []config.Registry, ceiling Network, denied bool) error {
	if err := (Network{Allow: slices.Clone(egress)}).Within(ceiling); err != nil {
		return err
	}

	// THE NAMES FIRST, WHATEVER THE LEVEL: one billet does not name reaches nothing it could hold.
	for _, r := range registries {
		if !r.Valid() {
			return fmt.Errorf("build.registries names %q, which is no registry billet names", r)
		}
	}

	switch ceiling.Level.Effective() {
	case config.EgressFull:
		return nil
	case config.EgressNone:
		if len(registries) > 0 {
			return fmt.Errorf("build.registries names %s, and server.workspaces.network.egress's level none reaches "+
				"no registry: set its level limited and allow the registry's hosts, or full", registries[0])
		}
	}

	packages := ceiling.PackageManagers && ceiling.Level.Effective() == config.EgressLimited && !denied

	var parsed []config.EgressEntry

	for _, raw := range ceiling.Allow {
		entry, err := config.ParseEgressEntry(raw)
		if err != nil {
			return fmt.Errorf("the configured network: %w", err)
		}

		parsed = append(parsed, entry)
	}

	for _, r := range registries {
		// A REGISTRY NAMED AND WITHOUT HOSTS IS REFUSED, never one passing every list by
		// reaching nothing it could hold.
		hosts, ok := config.RegistryHosts(r)
		if !ok || len(hosts) == 0 {
			return fmt.Errorf("build.registries names %q, which billet holds no hosts of", r)
		}

		if packages && config.RegistryCoveredByPackageHosts(r) {
			continue
		}

		for _, h := range hosts {
			e, err := config.ParseEgressEntry(h)
			if err != nil {
				return fmt.Errorf("registry %s's host %q is no egress entry: %w", r, h, err)
			}

			if slices.ContainsFunc(parsed, func(c config.EgressEntry) bool { return c.Covers(e) }) {
				continue
			}

			hint := "allow it"

			switch {
			case config.RegistryCoveredByPackageHosts(r) && !denied:
				hint += ", or turn on its package_managers"
			case config.RegistryCoveredByPackageHosts(r) && ceiling.PackageManagers:
				hint += " (its package_managers covers no build's registry while its deny list names a network, " +
					"which a build's guest is not refused, #1454)"
			}

			return fmt.Errorf("build.registries' %s reaches %s, which server.workspaces.network.egress does not: %s",
				r, h, hint)
		}
	}

	return nil
}

// portsWithin refuses a preview port ceiling does not name.
func (n Network) portsWithin(ceiling Network) error {
	for _, port := range n.PreviewPorts {
		if !slices.Contains(ceiling.PreviewPorts, port) {
			return fmt.Errorf("preview port %d is not one server.workspaces.network.preview_ports names", port)
		}
	}

	return nil
}

// Encode is the network as the ledger records it: a level and package_managers only where
// they were named, so a network written before levels were encodes as it did.
func (n Network) Encode() (string, error) {
	out := Network{Allow: n.Allow, PreviewPorts: n.PreviewPorts, Level: n.Level, PackageManagers: n.PackageManagers}
	if out.Allow == nil {
		out.Allow = []string{}
	}

	if out.PreviewPorts == nil {
		out.PreviewPorts = []uint16{}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode a workspace's network: %w", err)
	}

	return string(raw), nil
}

// ParseNetwork reads a network the ledger recorded: ErrNoNetwork for none, and an
// error for one that does not read or that Check refuses, never a guess.
func ParseNetwork(raw string) (Network, error) {
	if raw == "" {
		return Network{}, ErrNoNetwork
	}

	var n struct {
		Allow           *[]string          `json:"allow"`
		PreviewPorts    *[]uint16          `json:"preview_ports"`
		Level           config.EgressLevel `json:"level"`
		PackageManagers bool               `json:"package_managers"`
	}

	if err := json.Unmarshal([]byte(raw), &n); err != nil || n.Allow == nil || n.PreviewPorts == nil {
		return Network{}, errors.New("the workspace's recorded network does not read")
	}

	network := Network{Allow: *n.Allow, PreviewPorts: *n.PreviewPorts, Level: n.Level,
		PackageManagers: n.PackageManagers}
	if err := network.checkRecorded(); err != nil {
		return Network{}, err
	}

	return network, nil
}

// AgentAllowance is what billet added to a workspace's egress for one coding agent its
// golden carries (#1230), or that it omitted it.
type AgentAllowance struct {
	Component config.ImageComponent
	// Hosts are every host the agent is given; Covered those of them the workspace's own
	// list already reached, which were not added again.
	Hosts   []string
	Covered []string
	// Omitted says server.workspaces.network.omit_agent_hosts names it, so none was added.
	Omitted bool
}

// Effective is n with the hosts of every coding agent components carries added (#1230),
// outside the configured ceiling, except those omit names: what a workspace's node is asked
// to apply. components is what GoldenComponents.Read answers, and a golden that records none
// adds nothing; a record that does not read is the caller's could-not-tell. A host an entry
// already listed reaches (the same name in any case, or a wildcard above it) is not listed
// again; a union past MaxEgressEntries, which a list within MaxWorkspaceEgressEntries never
// reaches, is refused in words. The allowances say what each agent carried is given, all of
// its hosts whether listed already or not, or that it was omitted.
func (n Network) Effective(components []config.ImageComponent, omit []config.ImageComponent) (Network,
	[]AgentAllowance, error,
) {
	out := Network{Allow: slices.Clone(n.Allow), PreviewPorts: n.PreviewPorts, Level: n.Level,
		PackageManagers: n.PackageManagers}

	// FULL ADDS NOTHING: every public destination is its list, the agents' hosts among them,
	// so each agent carried is said to be reached through it, or omitted, which adds nothing
	// a full network does not reach anyway.
	if n.Level.Effective() == config.EgressFull {
		out.Allow = []string{}

		var allowances []AgentAllowance

		for _, c := range config.AgentComponents() {
			switch {
			case !slices.Contains(components, c):
			case slices.Contains(omit, c):
				allowances = append(allowances, AgentAllowance{Component: c, Omitted: true})
			default:
				hosts := config.AgentHosts(c)
				allowances = append(allowances, AgentAllowance{Component: c, Hosts: hosts, Covered: hosts})
			}
		}

		return out, allowances, nil
	}

	// OWN is what the workspace's list reaches, which says what was covered; LISTED is that
	// and what this adds, which says what is not listed twice.
	var own []config.EgressEntry

	for _, raw := range out.Allow {
		if e, err := config.ParseEgressEntry(raw); err == nil {
			own = append(own, e)
		}
	}

	listed := slices.Clone(own)

	var allowances []AgentAllowance

	for _, c := range config.AgentComponents() {
		if !slices.Contains(components, c) {
			continue
		}

		if slices.Contains(omit, c) {
			allowances = append(allowances, AgentAllowance{Component: c, Omitted: true})

			continue
		}

		hosts := config.AgentHosts(c)
		allowance := AgentAllowance{Component: c, Hosts: hosts}

		for _, h := range hosts {
			e, err := config.ParseEgressEntry(h)
			if err != nil {
				return Network{}, nil, fmt.Errorf("coding agent %s's host %q is no egress entry: %w", c, h, err)
			}

			covers := func(l config.EgressEntry) bool { return l.Covers(e) }

			if slices.ContainsFunc(own, covers) {
				allowance.Covered = append(allowance.Covered, h)

				continue
			}

			if !slices.ContainsFunc(listed, covers) {
				out.Allow = append(out.Allow, h)
				listed = append(listed, e)
			}
		}

		allowances = append(allowances, allowance)
	}

	// THE PACKAGE MANAGERS' HOSTS, a limited network's that asks for them, after the agents'.
	if n.PackageManagers && n.Level.Effective() == config.EgressLimited {
		for _, h := range config.PackageHosts() {
			e, err := config.ParseEgressEntry(h)
			if err != nil {
				return Network{}, nil, fmt.Errorf("package host %q is no egress entry: %w", h, err)
			}

			if !slices.ContainsFunc(listed, func(l config.EgressEntry) bool { return l.Covers(e) }) {
				out.Allow = append(out.Allow, h)
				listed = append(listed, e)
			}
		}
	}

	if len(out.Allow) > config.MaxEgressEntries {
		return Network{}, nil, fmt.Errorf("the workspace's egress and the hosts billet adds to it come to %d "+
			"entries, over the %d a workspace may have; narrow the egress, or omit an agent's hosts "+
			"(server.workspaces.network.omit_agent_hosts)", len(out.Allow), config.MaxEgressEntries)
	}

	return out, allowances, nil
}

// Configured is server.workspaces.network as a workspace's network is held to it: its list,
// its preview ports, its level and whether it adds the package managers' hosts (#1320). The
// one reading of it, the controller's and billet workspaces show's.
func Configured(c *config.WorkspaceNetwork) Network {
	level, packages := c.EgressShape()

	var allow []string
	if c.Egress != nil {
		allow = c.Egress.Allow
	}

	return Network{Allow: allow, PreviewPorts: c.PreviewPorts, Level: level, PackageManagers: packages}
}
