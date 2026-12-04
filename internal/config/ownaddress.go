package config

import (
	"fmt"
	"net/url"
	"strings"
)

// NodeEgress is node.egress: what this node does for its guests' network beside a tier's
// list and a workspace's network (#1437). Absent, nothing.
type NodeEgress struct {
	// OwnAddress has the node learn its own public IPv4 address and refuse it to every
	// workspace. Absent, nothing is learned and the node says it refuses no own address.
	OwnAddress *NodeOwnAddress `yaml:"own_address,omitempty"`
}

// NodeOwnAddress is node.egress.own_address (#1437): the HTTPS URL this node asks, when
// it starts and at each sweep, for the public IPv4 address its connections leave from.
// Every address it answered within a week is refused to every workspace, beside
// server.workspaces.network.egress.deny and the host's own networks, so a node behind a
// router that hairpins NAT keeps a full workspace off the router's public address when
// its provider changes it.
//
// THE ANSWER CAN ONLY ADD AN ADDRESS TO REFUSE, never open one, which is why a probe the
// operator does not run is trusted that far: a lie refuses some public address to
// workspaces, and a probe that answers nothing keeps what was learned before.
type NodeOwnAddress struct {
	// Probe is the URL: https, with a host, and no user information or fragment. Its
	// answer is one public IPv4 address as text, which services such as
	// https://api.ipify.org and https://ipv4.icanhazip.com write.
	Probe string `yaml:"probe"`
}

// validateEgressNode refuses a node.egress this node could not honour: an own address is
// refused to workspaces, which only a firecracker node runs.
func (c *Config) validateEgressNode() []error {
	e := c.Node.Egress
	if e == nil {
		return nil
	}

	if e.OwnAddress == nil {
		// A BLOCK THAT CHANGES NOTHING is refused, as an inert block is everywhere else.
		return []error{fmt.Errorf("node.egress changes nothing: set own_address")}
	}

	var errs []error

	if c.Node.Provider != ProviderFirecracker {
		errs = append(errs, fmt.Errorf("node.egress.own_address is set but this node's provider is %s, and only "+
			"a firecracker node runs workspaces", c.Node.Provider))
	}

	if err := CheckOwnAddressProbe(e.OwnAddress.Probe); err != nil {
		errs = append(errs, err)
	}

	return errs
}

// CheckOwnAddressProbe refuses a probe URL that is not https with a host, or carries user
// information or a fragment. The URL is not quoted: an operator may have written a token in
// its query.
func CheckOwnAddressProbe(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("node.egress.own_address.probe is required: the https URL this node asks for its " +
			"public IPv4 address")
	}

	u, err := url.Parse(raw)

	switch {
	case err != nil:
		return fmt.Errorf("node.egress.own_address.probe is not a URL")
	case u.Scheme != "https":
		return fmt.Errorf("node.egress.own_address.probe must be an https URL, so what it answers is the " +
			"address its certificate's host saw")
	case u.Hostname() == "":
		return fmt.Errorf("node.egress.own_address.probe names no host")
	case u.User != nil:
		return fmt.Errorf("node.egress.own_address.probe carries user information, which billet does not send")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return fmt.Errorf("node.egress.own_address.probe carries a fragment")
	case u.Opaque != "":
		return fmt.Errorf("node.egress.own_address.probe is not a URL with a host")
	}

	return nil
}

// OwnAddressProbe is this node's probe URL, empty when it learns no own address.
func (n *NodeConfig) OwnAddressProbe() string {
	if n == nil || n.Egress == nil || n.Egress.OwnAddress == nil {
		return ""
	}

	return n.Egress.OwnAddress.Probe
}
