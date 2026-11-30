package host

import (
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// reportDockerVerifiedOlderHosts names each registered host that runs a billet from
// before a Docker tier could name `<name>@verified` (ADR-037), while a tier does. The
// wire record does not say a host's backend, so every older host is named, as the
// Tart check names them.
//
// REPORTED, NOT REFUSED, unlike a verified Tart image: nothing on an older Docker host
// reads the file's image as a name (its image commands do nothing on docker), and its
// launches are held where they are sent, so the file is safe to write. What the
// operator needs to know is that such a tier is never placed on that host, and a tier
// whose every host is older waits.
func reportDockerVerifiedOlderHosts(env cli.Env, cfg *config.Config, hosts []alloc.NodeWire) {
	if !config.CatalogueNamesDockerVerified(cfg.Tiers) {
		return
	}

	var older []string

	for _, h := range hosts {
		if h.Decommissioned == "" && h.Max < nodeapi.VersionDockerVerified {
			release := h.Release
			if release == "" {
				release = "a release it did not name"
			}

			older = append(older, h.Name+" ("+release+")")
		}
	}

	if len(older) == 0 {
		return
	}

	slices.Sort(older)

	fmt.Fprintf(env.Stdout, "docker   a tier names a verified Docker image, and %d registered host(s) run "+
		"a billet from before tiers could: %s. Such a tier is never placed on a Docker host among them; "+
		"upgrade it to run the tier there\n", len(older), strings.Join(older, ", "))
}
