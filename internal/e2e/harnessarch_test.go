package e2e

import (
	"runtime"

	"github.com/junioryono/billet/internal/config"
)

// harnessArchitectures is what app.NodeArchitectures reports for a node of this
// kind: the declared shapes' architectures for ec2, and this host's for a
// backend that runs on it. The harness builds its loop without a config, so it
// says the same thing from what it has.
func harnessArchitectures(kind config.ProviderKind, shapes []config.RemoteShape) []config.Arch {
	switch {
	case kind == config.ProviderEC2:
		var archs []config.Arch
		for _, s := range shapes {
			if s.Arch != "" {
				archs = append(archs, s.Arch)
			}
		}

		return config.SortedArchs(archs)
	case kind.RunsOnHost():
		if a, ok := config.HostArch(runtime.GOARCH); ok {
			return []config.Arch{a}
		}
	}

	return nil
}
