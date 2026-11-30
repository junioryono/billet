package config

import (
	"fmt"
	"regexp"
	"strings"
)

// dockerVerifiedSuffix asks a Docker tier for the newest container its node made
// from billet's published guest image of that name and proved (ADR-037), the
// spelling a Firecracker tier uses for the newest generation proved to boot.
const dockerVerifiedSuffix = "@verified"

// dockerVerifiedName is what may stand before `@verified` on Docker: a published
// guest image's name, which is never a registry reference.
var dockerVerifiedName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// DockerVerifiedImage is the published image a Docker tier's `<name>@verified`
// names, and whether image is one. Any other image is a registry reference that
// docker reads as it is.
//
// NOT A DIGEST. A docker digest is `<name>@<algorithm>:<hex>`, and `verified`
// has no colon, so the two spellings cannot be confused, and a docker CLI handed
// this one refuses it as an invalid reference rather than pulling anything.
func DockerVerifiedImage(image string) (string, bool) {
	base, verified := strings.CutSuffix(strings.TrimSpace(image), dockerVerifiedSuffix)
	if !verified || base == "" {
		return "", false
	}

	return base, true
}

// checkDockerVerifiedImage refuses a `@verified` a Docker tier cannot mean.
func checkDockerVerifiedImage(image string) error {
	if _, verified := strings.CutSuffix(strings.TrimSpace(image), dockerVerifiedSuffix); !verified {
		return nil
	}

	base, _ := DockerVerifiedImage(image)
	if !dockerVerifiedName.MatchString(base) {
		return fmt.Errorf("%q names %s on docker, which takes the name of an image billet "+
			"publishes, such as ubuntu-2404-x64@verified: lowercase letters, digits, '.', '_' "+
			"and '-', and never a registry, a tag or a digest", image, dockerVerifiedSuffix)
	}

	return nil
}

// NamesDockerVerified reports whether the image this tier boots on Docker is
// `<name>@verified`. It says nothing of another backend, where the same spelling
// means something else.
func (t Tier) NamesDockerVerified() bool {
	_, verified := DockerVerifiedImage(t.ImageFor(ProviderDocker))

	return verified
}

// CatalogueNamesDockerVerified reports whether any tier a Docker node could launch
// names `@verified`, which a node from before ADR-037 hands to `docker run` as a
// reference and fails every launch of.
func CatalogueNamesDockerVerified(tiers []Tier) bool {
	for i := range tiers {
		if tiers[i].AcceptsProvider(ProviderDocker) && tiers[i].NamesDockerVerified() {
			return true
		}
	}

	return false
}

// dockerImageErrors refuses a `@verified` the image Docker would run cannot mean.
// Load and alloc.New both apply it, the second for a catalogue built in code.
//
// THE ARCHITECTURE IS REQUIRED, because the image a pull makes is the host's
// machine's, and a tier that names none would be placed on a node of either and
// run an image of the other there.
func (t Tier) dockerImageErrors(where string) []error {
	if _, named := t.Launch[ProviderDocker]; !named && !t.AcceptsProvider(ProviderDocker) {
		return nil
	}

	image := t.ImageFor(ProviderDocker)
	if err := checkDockerVerifiedImage(image); err != nil {
		return []error{fmt.Errorf("%s: docker's image %w", where, err)}
	}

	if _, verified := DockerVerifiedImage(image); verified && t.Arch == "" {
		return []error{fmt.Errorf("%s: docker's image %q is made on each node from billet's "+
			"published image for that node's machine, so the tier names its arch (x64 or arm64)",
			where, image)}
	}

	return nil
}
