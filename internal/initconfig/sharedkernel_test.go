package initconfig

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// --accept-shared-kernel GENERATES UNTRUSTED DOCKER TIERS AND THE NODE'S
// ACKNOWLEDGEMENT, for an organization and for a repository, and the file loads
// with nothing for `billet check` to refuse (ADR-034).
func TestGenerateDockerSharedKernel(t *testing.T) {
	for name, scope := range map[string]func(*Params){
		"organization": func(*Params) {},
		"repository":   func(p *Params) { p.Org, p.Repository = "", "someone/app" },
	} {
		t.Run(name, func(t *testing.T) {
			p := dockerParams()
			p.RunnerGroup, p.Workflows, p.SharedKernel = "", nil, true
			scope(&p)

			body, _, err := Generate(p)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}

			filled := strings.Replace(body, "app_id: 0", "app_id: 1", 1)
			filled = strings.Replace(filled, "installation_id: 0", "installation_id: 1", 1)

			cfg, err := config.Parse("generated", []byte(filled))
			if err != nil {
				t.Fatalf("the generated config does not load: %v\n\n%s", err, body)
			}

			if !cfg.Node.Docker.AcceptsUntrusted() {
				t.Errorf("the node does not accept untrusted work:\n%s", body)
			}
			if errs := cfg.DockerUntrustedErrors(); len(errs) > 0 {
				t.Errorf("billet check would refuse the generated config: %v", errs)
			}
			if len(cfg.Tiers) == 0 {
				t.Fatal("no tiers")
			}

			for i := range cfg.Tiers {
				tier := cfg.Tiers[i]
				if !config.SharesHostKernel(tier) || tier.RunnerGroup != "" || len(tier.Workflows) > 0 {
					t.Errorf("tier %q is not an untrusted container pool with no policy: %+v", tier.Label, tier)
				}
			}
		})
	}
}

// THE SAME CONFIG WITHOUT THE ACKNOWLEDGEMENT is one `billet check` refuses: its
// own node would refuse every job of every tier.
func TestCheckRefusesAnUnacknowledgedUntrustedDockerTier(t *testing.T) {
	p := dockerParams()
	p.RunnerGroup, p.Workflows, p.SharedKernel = "", nil, true

	body, _, err := Generate(p)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	body = strings.Replace(body, "app_id: 0", "app_id: 1", 1)
	body = strings.Replace(body, "installation_id: 0", "installation_id: 1", 1)
	body = strings.Replace(body, "  docker:\n    untrusted_isolation: shared-kernel\n", "", 1)

	cfg, err := config.Parse("generated", []byte(body))
	if err != nil {
		t.Fatalf("the config does not load: %v", err)
	}

	if cfg.Node.Docker.AcceptsUntrusted() {
		t.Fatal("the acknowledgement was not removed, so this test proves nothing")
	}
	if errs := cfg.DockerUntrustedErrors(); len(errs) != len(cfg.Tiers) {
		t.Errorf("want one refusal per untrusted docker tier (%d), got %v", len(cfg.Tiers), errs)
	}
}

// --accept-shared-kernel IS REFUSED WHERE IT MEANS NOTHING OR CONTRADICTS: on a
// backend with a boundary of its own, and beside a trusted pool's policy.
func TestGenerateRefusesAMisplacedSharedKernel(t *testing.T) {
	withPolicy := dockerParams()
	withPolicy.SharedKernel = true

	if _, _, err := Generate(withPolicy); err == nil || !strings.Contains(err.Error(), "one or the other") {
		t.Errorf("a shared kernel beside a trusted policy was not refused: %v", err)
	}

	firecracker := Params{Org: "acme", Provider: config.ProviderFirecracker, VCPU: 8,
		Memory: 32 * config.GiB, GOARCH: "amd64", SharedKernel: true}
	if _, _, err := Generate(firecracker); err == nil || !strings.Contains(err.Error(), "drop the flag") {
		t.Errorf("a shared kernel on firecracker was not refused: %v", err)
	}
}

// A DOCKER GENERATION WITH NEITHER ANSWER IS REFUSED, and the refusal offers both.
func TestTheDockerRefusalNamesBothAnswers(t *testing.T) {
	p := dockerParams()
	p.RunnerGroup, p.Workflows = "", nil

	_, _, err := Generate(p)
	if err == nil || !strings.Contains(err.Error(), "--accept-shared-kernel") ||
		!strings.Contains(err.Error(), "--runner-group") {
		t.Errorf("the refusal does not offer both answers: %v", err)
	}
}
