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
				return fmt.Errorf("line %d: server.workspaces.network.egress must be a mapping with an allow "+
					"list; a workspace's egress is always a list, and `allow: []` reaches only GitHub's runner "+
					"endpoints", key.Line)
			}

			egress := &TierEgress{}
			if err := egress.decode(val); err != nil {
				return err
			}

			n.Egress = egress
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

// CheckWorkspaceNetwork refuses an allowlist or preview ports admitted now as a
// workspace's (the configuration's, a request's, a golden's declared default) that its
// node could not apply with its coding agents' hosts: CheckWorkspaceNetworkWithin at
// MaxWorkspaceEgressEntries, the rest of a node's MaxEgressEntries kept for those hosts.
func CheckWorkspaceNetwork(where string, allow []string, ports []uint16) []error {
	return CheckWorkspaceNetworkWithin(where, allow, ports, MaxWorkspaceEgressEntries)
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
