package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/config"
)

// Network is what a workspace's guest may reach and what may reach it (ADR-017,
// #976): its egress allowlist, in a tier's grammar, and the preview ports the relay
// may open a connection to. Recorded on the workspace when it is created, carried to
// its node on every launch, and enforced there (#510).
type Network struct {
	Allow        []string `json:"allow"`
	PreviewPorts []uint16 `json:"preview_ports"`
}

// ErrNoNetwork is a workspace recorded with no network: one from before it was
// recorded (migration 91), which no node is asked to launch, since a workspace's
// egress is always a list.
var ErrNoNetwork = errors.New("the workspace records no network")

// Check refuses a network admitted now as a workspace's that its node could not apply
// with its coding agents' hosts (config.CheckWorkspaceNetwork).
func (n Network) Check() error {
	return errors.Join(config.CheckWorkspaceNetwork("the workspace's network", n.Allow, n.PreviewPorts)...)
}

// checkRecorded is Check for a network the ledger recorded, held to the
// config.MaxEgressEntries an earlier billet admitted it within, so a workspace recorded
// before room was kept for its coding agents' hosts still reads; whether its start fits
// them is Effective's to say.
func (n Network) checkRecorded() error {
	return errors.Join(config.CheckWorkspaceNetworkWithin("the workspace's network", n.Allow, n.PreviewPorts,
		config.MaxEgressEntries)...)
}

// Within refuses a network that reaches anything ceiling does not: an entry no entry
// of ceiling covers, or a preview port ceiling does not name.
func (n Network) Within(ceiling Network) error {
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

	for _, port := range n.PreviewPorts {
		if !slices.Contains(ceiling.PreviewPorts, port) {
			return fmt.Errorf("preview port %d is not one server.workspaces.network.preview_ports names", port)
		}
	}

	return nil
}

// Encode is the network as the ledger records it.
func (n Network) Encode() (string, error) {
	out := Network{Allow: n.Allow, PreviewPorts: n.PreviewPorts}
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
		Allow        *[]string `json:"allow"`
		PreviewPorts *[]uint16 `json:"preview_ports"`
	}

	if err := json.Unmarshal([]byte(raw), &n); err != nil || n.Allow == nil || n.PreviewPorts == nil {
		return Network{}, errors.New("the workspace's recorded network does not read")
	}

	network := Network{Allow: *n.Allow, PreviewPorts: *n.PreviewPorts}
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
	out := Network{Allow: slices.Clone(n.Allow), PreviewPorts: n.PreviewPorts}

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

	if len(out.Allow) > config.MaxEgressEntries {
		return Network{}, nil, fmt.Errorf("the workspace's egress and its golden's coding agents' hosts come to %d "+
			"entries, over the %d a workspace may have; narrow the egress or omit an agent's hosts "+
			"(server.workspaces.network.omit_agent_hosts)", len(out.Allow), config.MaxEgressEntries)
	}

	return out, allowances, nil
}
