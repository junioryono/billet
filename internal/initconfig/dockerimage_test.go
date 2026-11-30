package initconfig

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// BILLET'S IMAGE ON DOCKER IS UBUNTU 24.04 (ADR-037), so its label says so as a hosted
// runner's does; a name that only looks like it, or another image named verified,
// claims no release.
func TestADockerTierOnBilletsImageIsLabelledUbuntu2404(t *testing.T) {
	for _, tc := range []struct {
		image, goarch, want string
	}{
		{"ubuntu-2404-x64@verified", "amd64", "billet-2vcpu-ubuntu-2404"},
		{"ubuntu-2404-arm64@verified", "arm64", "billet-2vcpu-ubuntu-2404-arm"},
		{"ubuntu-2404-x64", "amd64", "billet-2vcpu-linux"},
		{"our-guest@verified", "amd64", "billet-2vcpu-linux"},
	} {
		got := tiers(2, 8*config.GiB, Params{Provider: config.ProviderDocker, Image: tc.image, GOARCH: tc.goarch})
		if len(got) != 1 || got[0].label != tc.want {
			t.Errorf("docker image %q on %s: tiers = %+v, want one tier labelled %s", tc.image, tc.goarch,
				got, tc.want)
		}
	}
}

// A DOCKER GENERATION ON BILLET'S IMAGE WRITES A FILE THAT LOADS, with the arch the
// image needs, and refuses the image of another machine by its flag, since a node
// makes its container of its own machine's image. The default is unchanged.
func TestADockerGenerationOnBilletsImageLoadsAndNamesItsMachine(t *testing.T) {
	p := Params{Org: "acme", Provider: config.ProviderDocker, VCPU: 8, Memory: 32 * config.GiB,
		GOARCH: "amd64", SharedKernel: true, Image: "ubuntu-2404-x64@verified"}

	body, _, err := Generate(p)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if !strings.Contains(body, "image: ubuntu-2404-x64@verified\n    arch: x64") {
		t.Fatalf("the generated tiers do not name the image and its arch:\n%s", body)
	}

	p.Image = "ubuntu-2404-arm64@verified"
	if _, _, err := Generate(p); err == nil || !strings.Contains(err.Error(), "--image") ||
		!strings.Contains(err.Error(), "ubuntu-2404-x64@verified") {
		t.Fatalf("another machine's image answered %v, want a refusal naming this one's", err)
	}

	p.Image = ""
	body, _, err = Generate(p)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(body, "image: "+DefaultRunnerImage) {
		t.Fatalf("the default image moved:\n%s", body)
	}
}
