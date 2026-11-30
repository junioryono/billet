package initconfig

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A GENERATED TIER NAMES ITS ARCHITECTURE, so placement keeps an -arm label on
// arm64 and `billet migrate workflows` can choose it (#965); every generated tier
// in one file names it, as config requires of every tier or none.
func TestAGeneratedTierNamesItsArchitecture(t *testing.T) {
	for goarch, want := range map[string]config.Arch{"amd64": config.ArchX64, "arm64": config.ArchARM64} {
		p := dockerParams()
		p.GOARCH = goarch

		body, _, err := Generate(p)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}

		body = strings.Replace(body, "app_id: 0", "app_id: 1", 1)
		body = strings.Replace(body, "installation_id: 0", "installation_id: 1", 1)

		cfg, err := config.Parse("generated", []byte(body))
		if err != nil {
			t.Fatalf("the generated config does not load: %v", err)
		}

		for _, tier := range cfg.Tiers {
			if tier.Arch != want {
				t.Errorf("%s: tier %q names arch %q, want %q", goarch, tier.Label, tier.Arch, want)
			}
		}
	}
}

// A CONTROL PLANE WRITTEN BEFORE GENERATED TIERS NAMED AN ARCHITECTURE still
// takes a join: the node's tiers lose their `arch`, rather than the merge
// refusing for naming it on some tiers and not others.
func TestAJoinIntoAControlPlaneWithNoArchitecturesDropsTheNodes(t *testing.T) {
	p := macProposal(t)

	old := controlPlane(t)
	old = []byte(strings.ReplaceAll(string(old), "    arch: x64\n", ""))

	before, err := config.Parse("old", old)
	if err != nil {
		t.Fatalf("the old control plane does not load: %v", err)
	}
	for _, tier := range before.Tiers {
		if tier.Arch != "" {
			t.Fatalf("the fixture still names an architecture on %q, so this proves nothing", tier.Label)
		}
	}

	m, err := MergeJoin(old, p, nil)
	if err != nil {
		t.Fatalf("MergeJoin into a control plane naming no architecture: %v", err)
	}

	cfg, err := config.Parse("merged", m.Body)
	if err != nil {
		t.Fatalf("the merged config does not load: %v", err)
	}
	for _, tier := range cfg.Tiers {
		if tier.Arch != "" {
			t.Errorf("merged tier %q names arch %q beside tiers that name none", tier.Label, tier.Arch)
		}
	}
}
