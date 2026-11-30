package initconfig

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A GENERATION FOR ANOTHER MACHINE NAMES NO ARCHITECTURE: this machine's would
// keep every tier off a target of another one.
func TestAGenerationForAnotherMachineNamesNoArchitecture(t *testing.T) {
	p := dockerParams()
	p.GOARCH = "arm64"
	p.ArchUnknown = true

	body, _, err := Generate(p)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(body, "arch:") {
		t.Errorf("a generation for another machine names an architecture:\n%s", body)
	}
}

// A NODE WRITTEN BEFORE INIT NAMED ARCHITECTURES JOINS A CONTROL PLANE THAT
// NAMES THEM: its tart tiers are arm64, which every Apple-silicon guest is.
func TestAnOlderMacJoinsAControlPlaneThatNamesArchitectures(t *testing.T) {
	p := macProposal(t)
	for _, tier := range p.Tiers {
		deleteKey(tier, "arch")
	}

	m, err := MergeJoin(controlPlane(t), p, nil)
	if err != nil {
		t.Fatalf("MergeJoin of an older Mac into a control plane naming architectures: %v", err)
	}

	cfg, err := config.Parse("merged", m.Body)
	if err != nil {
		t.Fatalf("the merged config does not load: %v", err)
	}
	for _, tier := range cfg.Tiers {
		if tier.Provider == config.ProviderTart && tier.Arch != config.ArchARM64 {
			t.Errorf("tart tier %q merged with arch %q, want arm64", tier.Label, tier.Arch)
		}
	}
}
