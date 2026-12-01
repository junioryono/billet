package config

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
)

// SSHGatewayConfig is server.ssh_gateway (#744, ADR-038): an SSH endpoint the user who
// triggered a job reaches with a key listed on their GitHub account, which lands them in
// that job's VM on a tier that sets debug.ssh. Absent, nothing listens. Served by the
// controller only, beside its operator socket.
type SSHGatewayConfig struct {
	// Listen is where the gateway binds, host:port. It is a public listener, which is its
	// point: nodes stay outbound-only and the gateway reaches a guest through the stream a
	// node dials back.
	Listen string `yaml:"listen"`
	// Address is the host:port a user dials, which every job's log prints. A name or an
	// address, never a wildcard: it is somewhere a user can reach.
	Address string `yaml:"address"`
	// HostKey is the gateway's private key, which every controller that may serve the
	// gateway should read from one file, so a failover keeps what users pinned. Absent,
	// one is made once under identity_dir.
	HostKey string `yaml:"host_key,omitempty"`
	// MaxSessions bounds the authenticated connections the gateway holds at once.
	MaxSessions int `yaml:"max_sessions,omitempty"`
}

// The gateway's session bound: its default, and the most it may be set to.
const (
	DefaultSSHGatewaySessions = 32
	MaxSSHGatewaySessions     = 256
)

// Sessions is the bound in force.
func (g *SSHGatewayConfig) Sessions() int {
	if g == nil || g.MaxSessions <= 0 {
		return DefaultSSHGatewaySessions
	}

	return g.MaxSessions
}

// Dialed is the host and port a user dials, as a job's log prints them. Only what
// validation passed reaches a caller.
func (g *SSHGatewayConfig) Dialed() (string, int) {
	if g == nil {
		return "", 0
	}

	host, port, err := net.SplitHostPort(g.Address)
	if err != nil {
		return "", 0
	}

	n, err := strconv.Atoi(port)
	if err != nil {
		return "", 0
	}

	return host, n
}

// SSHAttachable says the user who triggered a job on this tier may open a terminal in
// its VM over SSH.
func (t Tier) SSHAttachable() bool { return t.Attachable() && t.Debug.SSH }

// SSHGatewayServed says this config serves an SSH gateway that some tier uses.
func (c *Config) SSHGatewayServed() bool {
	return c.Server != nil && c.Server.SSHGateway != nil
}

// TargetAttachesOverSSH reports whether a tier of the named target lets its jobs'
// triggering users in over SSH, which reads GitHub's record of a run attempt and so asks
// that target's App for `actions: read`. PER TARGET for TargetNeedsRunEvidence's reason.
func (c *Config) TargetAttachesOverSSH(name string) bool {
	for i := range c.Tiers {
		target, ok := c.TierTarget(&c.Tiers[i])
		if ok && target.Name == name && c.Tiers[i].SSHAttachable() {
			return true
		}
	}

	return false
}

// validateSSHGateway checks server.ssh_gateway and the tiers that need it.
func (c *Config) validateSSHGateway() []error {
	if c.Server == nil {
		return nil
	}

	var errs []error

	g := c.Server.SSHGateway

	for i := range c.Tiers {
		t := &c.Tiers[i]
		if t.Debug != nil && t.Debug.SSH && g == nil {
			errs = append(errs, fmt.Errorf("tier %s: debug.ssh needs server.ssh_gateway, which is what a "+
				"triggering user reaches", t.Label))
		}
	}

	if g == nil {
		return errs
	}

	for _, field := range [][2]string{{"listen", g.Listen}, {"address", g.Address}} {
		key, addr := field[0], field[1]
		if addr != strings.TrimSpace(addr) {
			errs = append(errs, fmt.Errorf("server.ssh_gateway.%s %q has whitespace around it; write the address "+
				"alone", key, addr))

			continue
		}

		if err := validateHostPort("server.ssh_gateway."+key, addr); err != nil {
			errs = append(errs, err)
		}
	}

	if host, _, err := net.SplitHostPort(g.Address); err == nil {
		if ip := net.ParseIP(host); (ip == nil && !isHostname(host)) || isWildcardHost(host) {
			errs = append(errs, fmt.Errorf("server.ssh_gateway.address %q is not a host a user can dial: it is "+
				"printed in every job's log as the ssh command's host, so it names this gateway by a name or "+
				"an address, never a wildcard", g.Address))
		}
	}

	if listen := strings.TrimSpace(g.Listen); listen != "" {
		for _, field := range [][2]string{{"server.listen", c.Server.Listen},
			{"server.bootstrap_listen", c.Server.BootstrapListen}} {
			key, other := field[0], strings.TrimSpace(field[1])
			if other != "" && addressesOverlap(listen, other) {
				errs = append(errs, fmt.Errorf("server.ssh_gateway.listen is %q and %s is %q, which are the "+
					"same socket; give the gateway a port of its own", listen, key, other))
			}
		}

		if m := c.Server.Metrics; m != nil && addressesOverlap(listen, strings.TrimSpace(m.Listen)) {
			errs = append(errs, fmt.Errorf("server.ssh_gateway.listen is %q and server.metrics.listen is %q, "+
				"which are the same socket; give the gateway a port of its own", listen, m.Listen))
		}
	}

	if g.HostKey != "" && !filepath.IsAbs(g.HostKey) {
		errs = append(errs, fmt.Errorf("server.ssh_gateway.host_key must be an absolute path, got %q", g.HostKey))
	}

	if g.MaxSessions < 0 || g.MaxSessions > MaxSSHGatewaySessions {
		errs = append(errs, fmt.Errorf("server.ssh_gateway.max_sessions is %d; it is at most %d, and absent "+
			"means %d", g.MaxSessions, MaxSSHGatewaySessions, DefaultSSHGatewaySessions))
	}

	if !c.anyTierAttachesOverSSH() {
		errs = append(errs, errors.New("server.ssh_gateway is set but no tier sets debug.ssh, so it would "+
			"listen for nobody; set debug.ssh on the tiers it serves, or remove the block"))
	}

	return errs
}

func (c *Config) anyTierAttachesOverSSH() bool {
	for i := range c.Tiers {
		if c.Tiers[i].SSHAttachable() {
			return true
		}
	}

	return false
}
