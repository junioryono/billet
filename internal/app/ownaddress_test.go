package app

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/provider/firecracker"
)

// A NODE WITH node.egress.own_address BUILDS A PROVIDER THAT LEARNS ITS OWN ADDRESS (#1437),
// through FirecrackerOptions, the options its provider is built with; one without learns none.
// What it learns is kept under the node's state directory, never in its egress directory.
func TestANodeWithAProbeBuildsAProviderThatLearnsItsOwnAddress(t *testing.T) {
	t.Parallel()

	for name, probe := range map[string]string{"with a probe": "https://ipv4.example.net/", "without": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: t.TempDir()}}
			if probe != "" {
				cfg.Node.Egress = &config.NodeEgress{OwnAddress: &config.NodeOwnAddress{Probe: probe}}
			}

			p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			if learns, refuses := p.OwnAddress(); learns != (probe != "") || refuses {
				t.Fatalf("the provider says learns %v, refuses %v; want learns %v and nothing held", learns, refuses,
					probe != "")
			}
		})
	}

	if OwnAddresses(&config.Config{}) != nil || OwnAddresses(nil) != nil {
		t.Error("a config with no node learns an own address")
	}
}

// THE REQUIREMENT IS READ FROM server.workspaces.network.egress.require_own_address (#1437), and
// a config without the block requires nothing.
func TestTheOwnAddressRequirementIsReadFromTheWorkspacesNetwork(t *testing.T) {
	t.Parallel()

	required := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Network: &config.WorkspaceNetwork{RequireOwnAddress: true}}}}

	if !ownAddressRequired(required) {
		t.Error("require_own_address: true read as not required")
	}

	for name, cfg := range map[string]*config.Config{
		"nil":           nil,
		"no server":     {},
		"no workspaces": {Server: &config.ServerConfig{}},
		"not asked": {Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
			Network: &config.WorkspaceNetwork{}}}},
	} {
		if ownAddressRequired(cfg) {
			t.Errorf("%s read as required", name)
		}
	}
}
