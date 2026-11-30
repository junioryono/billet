package host

import (
	"bytes"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/lifeops"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A VERIFIED DOCKER IMAGE NAMES THE HOSTS THAT WILL NOT RUN IT (ADR-035), and nothing
// else: a host at the version, a decommissioned one, a catalogue that does not name it
// and another backend's spelling are each silent. LITERAL 52, so moving the constant
// cannot move the boundary a fleet already runs.
func TestACheckNamesTheOlderHostsAVerifiedDockerTierIsNeverPlacedOn(t *testing.T) {
	t.Parallel()

	tier := func(image string, provider config.ProviderKind) []config.Tier {
		return []config.Tier{{Label: "a", Provider: provider, Image: image}}
	}

	named := &config.Config{Tiers: tier("ubuntu-2404-x64@verified", config.ProviderDocker)}
	unnamed := &config.Config{Tiers: tier("ghcr.io/actions/actions-runner:latest", config.ProviderDocker)}
	firecracker := &config.Config{Tiers: tier("ubuntu-2404-x64@verified", config.ProviderFirecracker)}

	current := alloc.NodeWire{Name: "new-1", Max: nodeapi.VersionDockerVerified}
	older := alloc.NodeWire{Name: "old-1", Release: "v0.40.0", Max: 52}
	unsaid := alloc.NodeWire{Name: "unsaid-1"}
	gone := alloc.NodeWire{Name: "gone-1", Max: 1, Decommissioned: "2026-11-30T00:00:00Z"}

	for _, tc := range []struct {
		name  string
		cfg   *config.Config
		hosts []alloc.NodeWire
		want  string
	}{
		{name: "every host current", cfg: named, hosts: []alloc.NodeWire{current}},
		{name: "an older host", cfg: named, hosts: []alloc.NodeWire{current, older}, want: "old-1 (v0.40.0)"},
		{name: "a host that cannot say", cfg: named, hosts: []alloc.NodeWire{unsaid}, want: "unsaid-1"},
		{name: "an older host decommissioned", cfg: named, hosts: []alloc.NodeWire{current, gone}},
		{name: "no tier names it", cfg: unnamed, hosts: []alloc.NodeWire{older}},
		{name: "another backend's spelling", cfg: firecracker, hosts: []alloc.NodeWire{older}},
	} {
		var out bytes.Buffer

		reportDockerVerifiedOlderHosts(cli.Env{Stdout: &out}, tc.cfg, tc.hosts)

		switch {
		case tc.want == "" && out.Len() != 0:
			t.Errorf("%s: said %s", tc.name, out.String())
		case tc.want != "" && !strings.Contains(out.String(), tc.want):
			t.Errorf("%s: said %q, want %q", tc.name, out.String(), tc.want)
		}
	}
}

// A DOCKER NODE WHOSE TIERS RUN BILLET'S IMAGE GETS THE IMAGE REFRESH TIMER (ADR-035),
// which takes up each week's image; one whose tiers name only registry images does
// not, since its refresh would do nothing.
func TestUpArmsTheRefreshTimerOnADockerNodeRunningBilletsImage(t *testing.T) {
	t.Parallel()

	arch, _ := config.HostArch(runtime.GOARCH)

	for name, tc := range map[string]struct {
		image string
		want  bool
	}{
		"billet's image":   {image: "ubuntu-2404-x64@verified", want: true},
		"a registry image": {image: "ghcr.io/actions/actions-runner:latest"},
	} {
		cfg := &config.Config{
			Node:  &config.NodeConfig{Provider: config.ProviderDocker},
			Tiers: []config.Tier{{Label: "t", Provider: config.ProviderDocker, Arch: arch, Image: tc.image}},
		}

		f := &fakeConverger{}
		enableTimers(t.Context(), processEnv(), f, cfg, lifeops.UpRequest{})

		got := slices.Contains(f.trace, "enable "+deploy.ImagesRefreshTimerName)
		if got != tc.want {
			t.Errorf("%s: armed the refresh timer %v, want %v (%v)", name, got, tc.want, f.trace)
		}
	}
}
