package config

import (
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxPreviewPorts bounds a workspace's preview ports, which its node renders into one
// rule (provider.WorkspaceSpec.CheckPreviewPorts holds the same bound).
const MaxPreviewPorts = 64

// WorkspaceNetwork is `server.workspaces.network` (ADR-017, #976): the egress list and
// preview ports every workspace is given when its request names none, and the most any
// request may name. A workspace's egress is always a list, so the block is required
// wherever workspaces are configured.
type WorkspaceNetwork struct {
	// Egress is the allowlist, in a tier's grammar (ParseEgressEntry). Present means
	// listed: `allow: []` reaches GitHub's runner endpoints, the node's own services and
	// the hosts of the coding agents a workspace's golden carries (OmitAgentHosts), and
	// nothing else.
	Egress *TierEgress `yaml:"egress"`
	// PreviewPorts are the guest's TCP ports the relay may open a connection to, at
	// most MaxPreviewPorts of them; empty admits none.
	PreviewPorts []uint16 `yaml:"preview_ports,omitempty"`
	// OmitAgentHosts names coding agents whose hosts (AgentHosts) billet does not add to
	// the egress of a workspace whose golden carries them (#1230): the operator's control
	// over what billet adds outside Egress's ceiling. Empty adds every carried agent's.
	OmitAgentHosts []ImageComponent `yaml:"omit_agent_hosts,omitempty"`
	// Level and PackageManagers are egress.level and egress.package_managers (#1320), as
	// written; EgressShape says what they mean. Empty, the level is limited, with no
	// package manager's hosts: a block written before levels were means what it meant.
	Level           EgressLevel `yaml:"-"`
	PackageManagers *bool       `yaml:"-"`
	// Deny is egress.deny (#1320): IPv4 networks no workspace reaches whatever its level or
	// list, at most MaxEgressDeny, never a request's or a golden's to change. A node behind
	// NAT lists its own public address and its router's here.
	Deny []string `yaml:"-"`
	// RequireOwnAddress is egress.require_own_address (#1437): a workspace, a browser session
	// and a golden build (#1511) are placed only on a node whose registration says it learned
	// its own public address and refuses it (node.egress.own_address). A node that says no or
	// could not tell, or is too old to say, is placed none.
	RequireOwnAddress bool `yaml:"-"`
}

// EgressShape is the egress's level and whether the package managers' hosts are added: as
// written, and a level of limited given alone adds them, while a list given with no level
// reads as it always has, limited with none of them.
func (n *WorkspaceNetwork) EgressShape() (EgressLevel, bool) {
	if n.PackageManagers != nil {
		return n.Level, *n.PackageManagers
	}

	return n.Level, n.Level == EgressLimited
}

// UnmarshalYAML reads the block by hand, for a tier's reasons: `egress:` with nothing
// after it would otherwise decode to an open workspace, and a misspelled key to none.
func (n *WorkspaceNetwork) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.AliasNode {
		value = value.Alias
	}

	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: server.workspaces.network must be a mapping", value.Line)
	}

	var seen []string

	for i := 0; i+1 < len(value.Content); i += 2 {
		key, val := value.Content[i], value.Content[i+1]
		if val.Kind == yaml.AliasNode {
			val = val.Alias
		}

		// A KEY TWICE IS REFUSED, never the last one read: a second omit_agent_hosts would
		// otherwise silently undo the first.
		if slices.Contains(seen, key.Value) {
			return fmt.Errorf("line %d: server.workspaces.network names %q twice", key.Line, key.Value)
		}

		seen = append(seen, key.Value)

		switch key.Value {
		case "egress":
			if val.Kind != yaml.MappingNode {
				return fmt.Errorf("line %d: server.workspaces.network.egress must be a mapping: a workspace's "+
					"egress is always a list or a level (none, limited or full), and `allow: []` reaches only "+
					"GitHub's runner endpoints and the hosts billet adds", key.Line)
			}

			if err := n.decodeEgress(val); err != nil {
				return err
			}
		case "preview_ports":
			if err := val.Decode(&n.PreviewPorts); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.preview_ports must be a list of TCP "+
					"ports: %w", key.Line, err)
			}
		case "omit_agent_hosts":
			if err := val.Decode(&n.OmitAgentHosts); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.omit_agent_hosts must be a list of "+
					"coding agents: %w", key.Line, err)
			}
		default:
			return fmt.Errorf("line %d: server.workspaces.network has no key %q", key.Line, key.Value)
		}
	}

	return nil
}

// CheckWorkspaceNetworkWithin refuses an allowlist or preview ports a workspace's node
// could not apply: an entry ParseEgressEntry refuses, more than bound entries, an entry
// twice, or a preview port that is zero, repeated or past MaxPreviewPorts. where names the
// block in each error. A list read back from the ledger, or one no coding agent's hosts are
// added to (a golden's build), is held to MaxEgressEntries, the bound an earlier billet
// admitted it within.
func CheckWorkspaceNetworkWithin(where string, allow []string, ports []uint16, bound int) []error {
	var errs []error

	// PAST ITS BOUND A LIST IS REFUSED WHOLE, and none of its entries read or quoted: a
	// refusal's words stay as short as the bound they name.
	if len(allow) > bound {
		why := ""
		if bound < MaxEgressEntries {
			why = fmt.Sprintf(" (%d of the %d its node applies are kept for its coding agents' hosts)",
				MaxEgressEntries-bound, MaxEgressEntries)
		}

		return []error{fmt.Errorf("%s.egress.allow has %d entries, over the %d a workspace may have%s", where,
			len(allow), bound, why)}
	}

	if len(ports) > MaxPreviewPorts {
		return []error{fmt.Errorf("%s.preview_ports has %d ports, over the %d a workspace may have", where,
			len(ports), MaxPreviewPorts)}
	}

	for i, raw := range allow {
		if _, err := ParseEgressEntry(raw); err != nil {
			errs = append(errs, fmt.Errorf("%s.egress: %w", where, err))
		} else if slices.Contains(allow[:i], raw) {
			errs = append(errs, fmt.Errorf("%s.egress.allow lists %q twice", where, raw))
		}
	}

	for i, port := range ports {
		switch {
		case port == 0:
			errs = append(errs, fmt.Errorf("%s.preview_ports names port 0", where))
		case slices.Contains(ports[:i], port):
			errs = append(errs, fmt.Errorf("%s.preview_ports names port %d twice", where, port))
		}
	}

	return errs
}

// Covers reports whether every destination other reaches, e reaches too: the same
// name; a name, or a wildcard, below e's wildcard domain; or a prefix inside e's. An
// entry ParseEgressEntry produced is the only kind it judges.
func (e EgressEntry) Covers(other EgressEntry) bool {
	switch {
	case e.Prefix.IsValid() || other.Prefix.IsValid():
		return e.Prefix.IsValid() && other.Prefix.IsValid() && e.Prefix.Bits() <= other.Prefix.Bits() &&
			e.Prefix.Contains(other.Prefix.Addr())
	case !e.Wildcard:
		return !other.Wildcard && e.Name == other.Name
	case other.Wildcard:
		// *.example.com covers *.example.com and *.api.example.com.
		return other.Name == e.Name || strings.HasSuffix(other.Name, "."+e.Name)
	default:
		// *.example.com covers api.example.com and never example.com itself.
		return strings.HasSuffix(other.Name, "."+e.Name)
	}
}

// CheckOmitAgentHosts refuses an omit_agent_hosts entry that names no coding agent billet
// adds hosts for, or one named twice.
func CheckOmitAgentHosts(where string, omit []ImageComponent) []error {
	var errs []error

	for i, c := range omit {
		switch {
		case AgentHosts(c) == nil:
			errs = append(errs, fmt.Errorf("%s.omit_agent_hosts names %q, which is no coding agent billet adds "+
				"hosts for (%s)", where, c, agentComponentNames()))
		case slices.Contains(omit[:i], c):
			errs = append(errs, fmt.Errorf("%s.omit_agent_hosts names %q twice", where, c))
		}
	}

	return errs
}

func agentComponentNames() string {
	agents := AgentComponents()

	names := make([]string, 0, len(agents))
	for _, c := range agents {
		names = append(names, string(c))
	}

	return strings.Join(names, ", ")
}

// decodeEgress reads server.workspaces.network.egress: allow, level, package_managers, deny and
// require_own_address, each once, and no other key. Egress is always made, so a block naming a level alone is a list of
// nothing under it.
func (n *WorkspaceNetwork) decodeEgress(value *yaml.Node) error {
	egress := &TierEgress{}

	var seen []string

	for i := 0; i+1 < len(value.Content); i += 2 {
		key, val := value.Content[i], value.Content[i+1]

		if slices.Contains(seen, key.Value) {
			return fmt.Errorf("line %d: server.workspaces.network.egress names %q twice", key.Line, key.Value)
		}

		seen = append(seen, key.Value)

		switch key.Value {
		case "allow":
			if err := val.Decode(&egress.Allow); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.egress.allow must be a list of names and "+
					"prefixes: %w", key.Line, err)
			}
		case "level":
			var level string
			if val.Kind != yaml.ScalarNode || val.Decode(&level) != nil {
				return fmt.Errorf("line %d: server.workspaces.%w", key.Line, errNoEgressLevel)
			}

			n.Level = EgressLevel(level)
		case "deny":
			if err := val.Decode(&n.Deny); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.egress.deny must be a list of IPv4 networks: "+
					"%w", key.Line, err)
			}
		case "require_own_address":
			// A BLANK OR NULL VALUE IS REFUSED, never read as false: the YAML decoder leaves a bool
			// as it was for one, and a template that rendered nothing would place freely.
			if val.Kind != yaml.ScalarNode || val.Tag == "!!null" {
				return fmt.Errorf("line %d: server.workspaces.network.egress.require_own_address must be true or "+
					"false", key.Line)
			}

			if err := val.Decode(&n.RequireOwnAddress); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.egress.require_own_address must be true or "+
					"false: %w", key.Line, err)
			}
		case "package_managers":
			var on bool
			if err := val.Decode(&on); err != nil {
				return fmt.Errorf("line %d: server.workspaces.network.egress.package_managers must be true or "+
					"false: %w", key.Line, err)
			}

			n.PackageManagers = &on
		default:
			return fmt.Errorf("line %d: server.workspaces.network.egress has no key %q (allow, level, "+
				"package_managers, deny, require_own_address)", key.Line, key.Value)
		}
	}

	n.Egress = egress

	return nil
}
