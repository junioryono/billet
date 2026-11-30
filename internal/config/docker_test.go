package config

import (
	"strings"
	"testing"
)

// THE ACKNOWLEDGEMENT HAS ONE SPELLING: a misspelling is refused rather than
// read as either answer, and the block is refused where nothing reads it.
func TestTheDockerAcknowledgementHasOneSpelling(t *testing.T) {
	if errs := CheckDocker(DockerConfig{UntrustedIsolation: IsolationSharedKernel}); len(errs) != 0 {
		t.Errorf("the one value was refused: %v", errs)
	}
	if errs := CheckDocker(DockerConfig{}); len(errs) != 0 {
		t.Errorf("an absent value was refused: %v", errs)
	}
	if errs := CheckDocker(DockerConfig{UntrustedIsolation: "shared"}); len(errs) == 0 {
		t.Error("a misspelling was accepted")
	}

	if (&DockerConfig{UntrustedIsolation: "shared"}).AcceptsUntrusted() {
		t.Error("a misspelling accepts untrusted work")
	}
	var absent *DockerConfig
	if absent.AcceptsUntrusted() {
		t.Error("no block accepts untrusted work")
	}

	c := &Config{Node: &NodeConfig{Provider: ProviderFirecracker,
		Docker: &DockerConfig{UntrustedIsolation: IsolationSharedKernel}}}
	if errs := c.validateDockerNode(); len(errs) == 0 || !strings.Contains(errs[0].Error(), "only docker reads it") {
		t.Errorf("node.docker on a firecracker node was not refused: %v", errs)
	}
}

// A CONTAINER POOL IS AN UNTRUSTED TIER THAT CAN LAND ON DOCKER, alone or in a
// list, and nothing else is.
func TestWhichTiersShareTheHostKernel(t *testing.T) {
	for name, tc := range map[string]struct {
		tier Tier
		want bool
	}{
		"untrusted docker":           {Tier{Provider: ProviderDocker}, true},
		"untrusted, docker in list":  {Tier{Providers: []ProviderKind{ProviderFirecracker, ProviderDocker}}, true},
		"trusted docker":             {Tier{Provider: ProviderDocker, Trust: WorkloadTrusted}, false},
		"untrusted firecracker only": {Tier{Provider: ProviderFirecracker}, false},
	} {
		if got := SharesHostKernel(tc.tier); got != tc.want {
			t.Errorf("%s: SharesHostKernel = %v, want %v", name, got, tc.want)
		}
	}
}
