package config

import (
	"slices"
	"testing"
)

// EVERY REGISTRY'S HOST IS ONE NAME, never a wildcard or an address, and one registry's
// alone, so a refused name says which registry it would have been reached by.
func TestEveryRegistryHostIsOneRegistrysExactName(t *testing.T) {
	t.Parallel()

	seen := map[string]Registry{}

	for _, r := range Registries() {
		if !r.Valid() {
			t.Fatalf("%s is listed and not valid", r)
		}

		hosts, ok := RegistryHosts(r)
		if !ok || len(hosts) == 0 {
			t.Fatalf("%s names no hosts", r)
		}

		for _, h := range hosts {
			e, err := ParseEgressEntry(h)
			if err != nil || e.Wildcard || e.Prefix.IsValid() || e.Name != h {
				t.Fatalf("%s's %q is not one exact name: %+v, %v", r, h, e, err)
			}

			if other, dup := seen[h]; dup {
				t.Fatalf("%q is both %s's and %s's", h, other, r)
			}

			seen[h] = r

			if got, ok := RegistryOf(h); !ok || got != r {
				t.Fatalf("RegistryOf(%q) = %q, %v; want %s", h, got, ok, r)
			}
		}
	}

	if len(seen) > MaxEgressEntries {
		t.Fatalf("the registries name %d hosts, past the %d a build's list may have", len(seen), MaxEgressEntries)
	}

	for _, r := range []Registry{"", "dockerhub", "Docker-Hub", "mcr"} {
		if r.Valid() {
			t.Fatalf("%q is valid", r)
		}

		if _, ok := RegistryHosts(r); ok {
			t.Fatalf("%q has hosts", r)
		}
	}

	if r, ok := RegistryOf("example.com"); ok {
		t.Fatalf("RegistryOf(example.com) = %s", r)
	}
}

// THE PACKAGE MANAGERS' HOSTS CARRY DOCKER HUB'S, GHCR'S AND QUAY'S LISTS WHOLE, from the
// registries' one list, so a configuration adding them covers those three in a build, and
// not ECR Public's, which no package manager reaches.
func TestThePackageHostsCarryTheirRegistriesWhole(t *testing.T) {
	t.Parallel()

	packages := PackageHosts()

	for _, r := range []Registry{RegistryDockerHub, RegistryGHCR, RegistryQuay} {
		hosts, _ := RegistryHosts(r)
		for _, h := range hosts {
			if !slices.Contains(packages, h) {
				t.Fatalf("the package managers' hosts leave out %s's %s", r, h)
			}
		}

		if !RegistryCoveredByPackageHosts(r) {
			t.Fatalf("%s is not covered by the package managers' hosts", r)
		}
	}

	if RegistryCoveredByPackageHosts(RegistryECRPublic) {
		t.Fatal("ECR Public is covered by the package managers' hosts")
	}

	if RegistryCoveredByPackageHosts("mcr") {
		t.Fatal("a registry that is none is covered")
	}
}

// A HOST LIST HANDED OUT IS A COPY: a caller appending to it changes no registry.
func TestRegistryHostsIsACopy(t *testing.T) {
	t.Parallel()

	hosts, _ := RegistryHosts(RegistryGHCR)
	hosts[0] = "changed.example"

	if again, _ := RegistryHosts(RegistryGHCR); again[0] != "ghcr.io" {
		t.Fatalf("GHCR's hosts are %v after a caller changed its copy", again)
	}
}

// THE REGISTRIES ARE ONE LIST: every one with hosts is one of Registries, which a wire step pins,
// and one of Registries has hosts, so none is accepted that the list does not name.
func TestTheRegistriesAreOneList(t *testing.T) {
	t.Parallel()

	for r := range registryHosts {
		if !slices.Contains(Registries(), r) {
			t.Errorf("%s has hosts and is not one of Registries", r)
		}
	}

	if len(registryHosts) != len(Registries()) {
		t.Errorf("%d registries have hosts, and Registries names %d", len(registryHosts), len(Registries()))
	}
}
