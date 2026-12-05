package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hosttype"
)

// withHostType makes this host read as answer for the length of a test. Not parallel:
// readHostType is the package's.
func withHostType(t *testing.T, answer hosttype.Answer) {
	t.Helper()
	was := readHostType
	readHostType = func() hosttype.Answer { return answer }
	t.Cleanup(func() { readHostType = was })
}

// WHAT `billet check` SAYS OF A FIRECRACKER NODE'S EC2 TYPE: nothing off EC2, a metal
// type as metal, and a warning (never a refusal) for a nested type no probe measured or a
// reading that could not tell. A node that is not a Firecracker node says nothing.
func TestTheCheckSaysWhatThisHostTypeWasMeasuredToHold(t *testing.T) {
	firecracker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}
	for name, c := range map[string]struct {
		cfg      *config.Config
		answer   hosttype.Answer
		says     string
		warning  bool
		silently bool
	}{
		"not EC2":        {firecracker, hosttype.Answer{Kind: hosttype.NotEC2}, "", false, true},
		"metal":          {firecracker, hosttype.Answer{Kind: hosttype.EC2, Type: "m8i.metal-48xl"}, "bare metal", false, false},
		"unprobed":       {firecracker, hosttype.Answer{Kind: hosttype.EC2, Type: "r8i.2xlarge"}, "no dated probe measured", true, false},
		"could not tell": {firecracker, hosttype.Answer{Reason: "read /sys: denied"}, "could not tell", true, false},
		"an unprobed size of a probed family": {firecracker, hosttype.Answer{Kind: hosttype.EC2, Type: "m8id.12xlarge"},
			"m8id.4xlarge, of the same family, holds back 1 vCPU and 9GiB", true, false},
		"a docker node": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}},
			hosttype.Answer{Kind: hosttype.EC2, Type: "r8i.2xlarge"}, "", false, true},
	} {
		withHostType(t, c.answer)
		line, warning := NodeHostTypeLine(c.cfg)
		switch {
		case c.silently && line != "":
			t.Errorf("%s: said %q", name, line)
		case !c.silently && !strings.Contains(line, c.says):
			t.Errorf("%s: said %q, want it to say %q", name, line, c.says)
		case warning != c.warning:
			t.Errorf("%s: warning %v, want %v", name, warning, c.warning)
		}
	}
}

// A FIRECRACKER NODE ON A PROBED NESTED TYPE OFFERS WHAT THE TYPE OFFERS, through the one
// definition `billet node` and `billet check` share: the host type its DMI names, read
// through readHostType, takes its measured share off what was detected. A docker node on
// the same host, and a Firecracker node whose host is not EC2's, offer what they detect.
func TestANodeOnAProbedTypeHoldsBackItsMeasuredShare(t *testing.T) {
	// AN m8id.xlarge AS ITS KERNEL REPORTS IT, so the share is held back whatever machine
	// runs the test: on one smaller than the offer, nothing would be.
	vcpu, memory := 4, 16078396*config.KiB
	was := detectHostCapacity
	detectHostCapacity = func() (int, config.ByteSize, error) { return vcpu, memory, nil }
	t.Cleanup(func() { detectHostCapacity = was })
	host, ok := config.ProbedNestedType("m8id.xlarge")
	if !ok {
		t.Fatal("m8id.xlarge is no probed type")
	}
	offerVCPU, offerMemory := host.Offers()

	withHostType(t, hosttype.Answer{Kind: hosttype.EC2, Type: "m8id.xlarge"})
	got, err := NodeContribution(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}})
	if err != nil {
		t.Fatalf("contribution: %v", err)
	}
	if got.VCPU != offerVCPU || got.Memory != offerMemory || got.HostType != "m8id.xlarge" {
		t.Fatalf("a Firecracker node on an m8id.xlarge offers %d vCPU and %s (held for %q); want %d and %s",
			got.VCPU, got.Memory, got.HostType, offerVCPU, offerMemory)
	}

	docker, err := NodeContribution(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}})
	if err != nil || docker.VCPU != vcpu || docker.Memory != memory || docker.HostType != "" {
		t.Fatalf("a docker node on the same host offers %+v (%v); want what it detected", docker, err)
	}

	withHostType(t, hosttype.Answer{Kind: hosttype.NotEC2})
	plain, err := NodeContribution(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}})
	if err != nil || plain.VCPU != vcpu || plain.Memory != memory || plain.HostType != "" {
		t.Fatalf("a Firecracker node off EC2 offers %+v (%v); want what it detected", plain, err)
	}

	withHostType(t, hosttype.Answer{Kind: hosttype.EC2, Type: "m8id.xlarge"})
	line, warning := NodeHostTypeLine(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}})
	if warning || !strings.Contains(line, "m8id.xlarge, nested virtualisation, probed 2026-12-05") ||
		!strings.Contains(line, "holds back 1 vCPU and 6GiB") {
		t.Fatalf("the check says %q (warning %v) of a probed type", line, warning)
	}
}

// ONE RULE FOR BOTH READERS of a host's type: a Firecracker node's probed nested type,
// and nothing for another provider, a host off EC2, a reading that could not tell, or a
// type no probe measured, whatever the reading says.
func TestProbedHostTypeIsAFirecrackerNodesProbedTypeAlone(t *testing.T) {
	t.Parallel()
	probed := func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.EC2, Type: "m8id.xlarge"} }
	if h := ProbedHostType(config.ProviderFirecracker, probed); h.Name != "m8id.xlarge" || h.ReserveVCPU != 1 {
		t.Fatalf("a Firecracker node on a probed m8id.xlarge: %+v", h)
	}
	for name, c := range map[string]struct {
		provider config.ProviderKind
		read     func() hosttype.Answer
	}{
		"a docker node":   {config.ProviderDocker, probed},
		"off EC2":         {config.ProviderFirecracker, func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.NotEC2} }},
		"could not tell":  {config.ProviderFirecracker, func() hosttype.Answer { return hosttype.Answer{Type: "m8id.xlarge"} }},
		"a type unprobed": {config.ProviderFirecracker, func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.EC2, Type: "m8i.2xlarge"} }},
		"a metal type":    {config.ProviderFirecracker, func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.EC2, Type: "z1d.metal"} }},
	} {
		if h := ProbedHostType(c.provider, c.read); h != (config.HostType{}) {
			t.Errorf("%s: %+v, want none", name, h)
		}
	}
}
