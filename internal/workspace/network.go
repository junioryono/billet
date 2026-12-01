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

// Check refuses a network a node could not apply.
func (n Network) Check() error {
	return errors.Join(config.CheckWorkspaceNetwork("the workspace's network", n.Allow, n.PreviewPorts)...)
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
	if err := network.Check(); err != nil {
		return Network{}, err
	}

	return network, nil
}
