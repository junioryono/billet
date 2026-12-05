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
