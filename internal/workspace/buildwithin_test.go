package workspace

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A BUILD'S REGISTRIES ARE HELD TO THE CEILING AS ITS LISTED HOSTS ARE (#1513): a full ceiling
// covers every one; one adding the package managers' hosts covers a registry all of whose hosts
// are among them and no other; a list covers one only by covering each of its hosts; and a
// refusal names the registry and the host it reaches.
func TestABuildsRegistriesAreHeldToTheCeiling(t *testing.T) {
	t.Parallel()

	ecr, _ := config.RegistryHosts(config.RegistryECRPublic)
	docker, _ := config.RegistryHosts(config.RegistryDockerHub)

	full := Network{Level: config.EgressFull}
	packages := Network{Level: config.EgressLimited, PackageManagers: true, Allow: []string{}}
	listsECR := Network{Allow: ecr}
	wildcard := Network{Allow: []string{"*.docker.com", "*.docker.io"}}
	lacking := Network{Allow: docker[:len(docker)-1]}
	none := Network{Level: config.EgressNone}

	for name, c := range map[string]struct {
		egress     []string
		registries []config.Registry
		ceiling    Network
		want       string
	}{
		"every registry under full":                  {nil, config.Registries(), full, ""},
		"docker hub under the package managers":      {nil, []config.Registry{config.RegistryDockerHub}, packages, ""},
		"ghcr and quay under the package managers":   {nil, []config.Registry{config.RegistryGHCR, config.RegistryQuay}, packages, ""},
		"ecr public under the package managers":      {nil, []config.Registry{config.RegistryECRPublic}, packages, "build.registries' ecr-public reaches public.ecr.aws, which server.workspaces.network.egress does not: allow it"},
		"ecr public under a list naming its hosts":   {nil, []config.Registry{config.RegistryECRPublic}, listsECR, ""},
		"docker hub under wildcards above its hosts": {nil, []config.Registry{config.RegistryDockerHub}, wildcard, ""},
		"docker hub under a list lacking one host":   {nil, []config.Registry{config.RegistryDockerHub}, lacking, "build.registries' docker-hub reaches " + docker[len(docker)-1] + ", which server.workspaces.network.egress does not: allow it, or turn on its package_managers"},
		"docker hub under none":                      {nil, []config.Registry{config.RegistryDockerHub}, none, "build.registries names docker-hub, and server.workspaces.network.egress's level none reaches no registry: set its level limited and allow the registry's hosts, or full"},
		"a list the ceiling lacks, with registries":  {[]string{"other.org"}, []config.Registry{config.RegistryDockerHub}, packages, `"other.org" reaches what`},
		"a registry that is none":                    {nil, []config.Registry{"mcr"}, wildcard, `"mcr", which is no registry`},
		"a registry that is none under full":         {nil, []config.Registry{"mcr"}, full, `"mcr", which is no registry`},
		"a registry that is none under none":         {nil, []config.Registry{"mcr"}, none, `"mcr", which is no registry`},
		"no registries under a list":                 {[]string{"registry-1.docker.io"}, nil, wildcard, ""},
	} {
		err := BuildWithin(c.egress, c.registries, c.ceiling, false)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: BuildWithin = %v, want nil", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: BuildWithin = %v, want a refusal saying %q", name, err, c.want)
		}
	}
}

// A REFUSAL OFFERS THE PACKAGE MANAGERS' COVER ONLY FOR A REGISTRY IT WOULD COVER: ECR Public's
// hosts are none of theirs, so its refusal says to allow the host and nothing else.
func TestARefusalOffersThePackageManagersOnlyWhereTheyCover(t *testing.T) {
	t.Parallel()

	other := Network{Allow: []string{"other.example"}}

	err := BuildWithin(nil, []config.Registry{config.RegistryECRPublic}, other, false)
	if err == nil || err.Error() != "build.registries' ecr-public reaches public.ecr.aws, which "+
		"server.workspaces.network.egress does not: allow it" {
		t.Errorf("ECR Public refused: %v", err)
	}

	err = BuildWithin(nil, []config.Registry{config.RegistryGHCR}, other, false)
	if err == nil || err.Error() != "build.registries' ghcr reaches ghcr.io, which server.workspaces.network.egress "+
		"does not: allow it, or turn on its package_managers" {
		t.Errorf("GHCR refused: %v", err)
	}
}

// THE PACKAGE MANAGERS' COVER IS A LIMITED CEILING'S: a configured network naming
// package_managers with a level that takes none covers no registry by it.
func TestThePackageManagersCoverIsALimitedCeilings(t *testing.T) {
	t.Parallel()

	err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub},
		Network{Level: config.EgressNone, PackageManagers: true}, false)
	if err == nil || !strings.Contains(err.Error(), "level none reaches no registry") {
		t.Fatalf("BuildWithin = %v, want docker hub refused under none", err)
	}
}

// WHERE THE OPERATOR DENIES ANY NETWORK, THE PACKAGE MANAGERS' HOSTS COVER NO BUILD'S REGISTRY,
// and its refusal offers no package_managers: a build's guest is on its node's bridge, where
// the deny list a workspace is refused in its namespace does not reach.
func TestADenyListTakesThePackageManagersCoverAway(t *testing.T) {
	t.Parallel()

	packages := Network{Level: config.EgressLimited, PackageManagers: true, Allow: []string{}}

	if err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, packages, false); err != nil {
		t.Fatalf("no deny list: BuildWithin = %v", err)
	}

	err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, packages, true)
	if err == nil || err.Error() != "build.registries' docker-hub reaches registry-1.docker.io, which "+
		"server.workspaces.network.egress does not: allow it (its package_managers covers no build's registry "+
		"while its deny list names a network, which a build's guest is not refused, #1454)" {
		t.Errorf("a deny list: BuildWithin = %v, want docker hub held to the list, saying why package_managers "+
			"does not cover it", err)
	}

	// A DENY LIST WITH NO PACKAGE MANAGERS' COVER TO TAKE AWAY OFFERS NOTHING OF IT.
	err = BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, Network{Allow: []string{"other.example"}}, true)
	if err == nil || err.Error() != "build.registries' docker-hub reaches registry-1.docker.io, which "+
		"server.workspaces.network.egress does not: allow it" {
		t.Errorf("a deny list and no package managers: BuildWithin = %v", err)
	}
}
