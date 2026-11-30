package initconfig

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
)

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
