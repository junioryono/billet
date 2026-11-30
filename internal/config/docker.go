package config

import (
	"fmt"
	"slices"
)

// DockerConfig is the container backend's node settings.
type DockerConfig struct {
	// UntrustedIsolation is the operator's acknowledgement that untrusted work
	// shares this host's kernel, and its ABSENCE refuses untrusted work here, as
	// it did before the setting existed.
	//
	// A container is not a boundary: a kernel exploit from inside one is root on
	// the host. The setting exists because the alternative measured worse. A
	// trusted pool admits only exact (workflow, branch) pairs, and GitHub
	// matches the run's own branch, so a pull request's checks never run there
	// (2026-11-30). Naming the one value is the operator accepting the shared
	// kernel for code from PRIVATE repositories; the control plane proves GitHub
	// keeps public ones out of the pool before every registration (ADR-034).
	UntrustedIsolation DockerIsolation `yaml:"untrusted_isolation,omitempty"`
}

// DockerIsolation names what an untrusted container is confined by.
type DockerIsolation string

// IsolationSharedKernel is the one value: none beyond a container, which shares
// the host's kernel. Spelled as what it is, so the line that enables it says so.
const IsolationSharedKernel DockerIsolation = "shared-kernel"

// CheckDocker validates the container block.
//
// A MISSPELLING MUST NOT READ AS "NO ACKNOWLEDGEMENT" any more than it may read
// as one: an operator who typed something meant something, and only the empty
// string is the operator who did not.
func CheckDocker(d DockerConfig) []error {
	switch d.UntrustedIsolation {
	case "", IsolationSharedKernel:
		return nil
	default:
		return []error{fmt.Errorf("node.docker.untrusted_isolation is %q, and the only value is %q: "+
			"it accepts that an untrusted job's container shares this host's kernel, for code from "+
			"private repositories only", d.UntrustedIsolation, IsolationSharedKernel)}
	}
}

// AcceptsUntrusted reports whether a docker node with this block runs untrusted
// work. A nil block does not.
func (d *DockerConfig) AcceptsUntrusted() bool {
	return d != nil && d.UntrustedIsolation == IsolationSharedKernel
}

// validateDockerNode checks the container block, and refuses it on any other
// backend for node.tart's reason: nothing else reads it.
func (c *Config) validateDockerNode() []error {
	if c.Node.Docker == nil {
		return nil
	}

	if c.Node.Provider != ProviderDocker {
		return []error{fmt.Errorf("node.docker is set but this node's provider is %s, and only "+
			"docker reads it", c.Node.Provider)}
	}

	return CheckDocker(*c.Node.Docker)
}

// SharesHostKernel reports whether a tier puts untrusted work where a container
// may run it, which is what requires a pool GitHub keeps private.
func SharesHostKernel(t Tier) bool {
	return t.Trust.Effective() == WorkloadUntrusted &&
		slices.Contains(t.AcceptableProviders(), ProviderDocker)
}

// DockerUntrustedErrors names each untrusted tier a one-file config's own docker
// node would refuse every job of, because the tier runs nowhere else. `billet
// check` refuses on it; it is not a load rule, because such a config has always
// loaded and an upgrade must not stop it starting. A node's file elsewhere
// cannot be seen from here; that node refuses at launch.
func (c *Config) DockerUntrustedErrors() []error {
	if c.Node == nil || c.Node.Provider != ProviderDocker || c.Node.Docker.AcceptsUntrusted() {
		return nil
	}

	var errs []error

	for i := range c.Tiers {
		t := c.Tiers[i]
		if !SharesHostKernel(t) || !slices.Equal(t.AcceptableProviders(), []ProviderKind{ProviderDocker}) {
			continue
		}

		errs = append(errs, fmt.Errorf("tier %q is untrusted and runs only on docker, and this "+
			"node refuses untrusted work: a container shares the host's kernel. Either make the "+
			"tier trusted (a runner group restricted to its workflows), or accept the shared "+
			"kernel for private repositories with node.docker.untrusted_isolation: %s",
			t.Label, IsolationSharedKernel))
	}

	return errs
}
