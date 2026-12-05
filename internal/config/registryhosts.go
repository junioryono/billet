package config

import "slices"

// Registry is a container registry an application's golden build may name in
// build.registries (#1513), in place of the hosts it reaches: its API, its token service
// and the CDN it sends a layer's download to, which an author cannot know without failing
// first. A closed set.
type Registry string

// The registries a build may name.
const (
	RegistryDockerHub Registry = "docker-hub"
	RegistryGHCR      Registry = "ghcr"
	RegistryQuay      Registry = "quay"
	RegistryECRPublic Registry = "ecr-public"
)

// registryHosts is each registry's hosts, the one list of them: PackageHosts takes Docker
// Hub's, GHCR's and Quay's from here. Each is pinned to what was measured, with its date,
// never to a registry's documentation alone, and every entry is a name, never a wildcard: a
// CDN's shared domain (cloudfront.net) reaches every one of its customers.
//
// A layer's download is measured as a client asks for it: an anonymous token from the
// registry's token service, the manifest, then the layer's blob, whose redirect names the
// host the layer comes from.
//
//   - docker-hub: registry-1.docker.io, its API, and auth.docker.io, its token service
//     (https://docs.docker.com/desktop/setup/allow-list/); production.cloudfront.docker.com,
//     where dockerd in a build's guest on ubuntu-01 was sent for a layer and refused on
//     2026-12-04 (#1513), and where a blob of library/alpine and of library/hello-world was
//     redirected from a development Mac, four times out of four, on 2026-12-04; and
//     production.cloudflare.docker.com, the other CDN Docker names (the Claude Code list cited
//     at PackageHosts), which no measurement here was sent to.
//   - ghcr: ghcr.io, its API and token service, and pkg-containers.githubusercontent.com,
//     where a blob of linuxcontainers/alpine was redirected, three times out of three
//     (2026-12-04).
//   - quay: quay.io, its API and token service; cdn01.quay.io, where a blob of
//     prometheus/busybox was redirected, three times out of three (2026-12-04, and three
//     times earlier the same day for PackageHosts); and cdn.quay.io, kept from #1320's list,
//     which no measurement here was sent to. Another CDN name Quay sends a download to is not
//     added until it is measured.
//   - ecr-public: public.ecr.aws, its API and token service, and d5l0dvt14r5h8.cloudfront.net,
//     the CloudFront distribution a blob of docker/library/hello-world, nginx/nginx and
//     amazonlinux/amazonlinux was each redirected to, five times out of five (2026-12-04). A
//     download sent to another distribution is measured again and its name added, never
//     *.cloudfront.net, which is every CloudFront customer's.
//
// Each redirect above was measured again from an EC2 host the same day, three times for
// each registry, and went to the same host every time; and each list is measured by a pull
// from a real listed guest (internal/e2e's TestRealFirecrackerEachRegistryPresetPulls), which
// on ubuntu-01 on 2026-12-05 pulled a fresh image through dockerd in a guest listing one
// registry's hosts alone, for each of the four, the guest's resolver refusing another's.
// Microsoft's registry is not one: it redirected a layer to a regional name
// (westus.data.mcr.microsoft.com, 2026-12-04), which differs by where its client is.
var registryHosts = map[Registry][]string{
	RegistryDockerHub: {"registry-1.docker.io", "auth.docker.io", "production.cloudfront.docker.com",
		"production.cloudflare.docker.com"},
	RegistryGHCR:      {"ghcr.io", "pkg-containers.githubusercontent.com"},
	RegistryQuay:      {"quay.io", "cdn.quay.io", "cdn01.quay.io"},
	RegistryECRPublic: {"public.ecr.aws", "d5l0dvt14r5h8.cloudfront.net"},
}

// Registries is every registry a build may name, in the order the documentation lists them.
func Registries() []Registry {
	return []Registry{RegistryDockerHub, RegistryGHCR, RegistryQuay, RegistryECRPublic}
}

// Valid reports whether r is one of Registries: the one list of them, which a wire step pins.
func (r Registry) Valid() bool { return slices.Contains(Registries(), r) }

// RegistryHosts is every host r reaches, false for a registry that is none.
func RegistryHosts(r Registry) ([]string, bool) {
	hosts, ok := registryHosts[r]

	return slices.Clone(hosts), ok
}

// RegistryOf is the registry whose hosts name host exactly, false for none. A host is one
// registry's at most.
func RegistryOf(host string) (Registry, bool) {
	for _, r := range Registries() {
		if slices.Contains(registryHosts[r], host) {
			return r, true
		}
	}

	return "", false
}

// RegistryCoveredByPackageHosts reports whether every host of r is one of PackageHosts: a
// configured workspaces' network that adds the package managers' hosts has allowed each of
// them already, so it covers r in a build (#1513).
func RegistryCoveredByPackageHosts(r Registry) bool {
	hosts, ok := registryHosts[r]
	if !ok {
		return false
	}

	packages := PackageHosts()

	for _, h := range hosts {
		if !slices.Contains(packages, h) {
			return false
		}
	}

	return true
}
