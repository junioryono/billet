package config

import "testing"

// AN IMAGE RELEASED BY ITS TAG NAMES ITS RELEASE: cirruslabs tags its runner
// images `ubuntu-runner-arm64:24.04`, which `billet init` writes for a Mac's
// Linux tier, and a tier on it is then one `billet migrate workflows` can choose
// for `ubuntu-24.04-arm`. A tag that is not a release names none.
func TestAnImageReleasedByItsTagNamesItsRelease(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/cirruslabs/ubuntu-runner-arm64:24.04": "24.04",
		"ghcr.io/cirruslabs/ubuntu-runner-arm64:22.04": "22.04",
		"ubuntu:24.04":                                  "24.04",
		"ubuntu-2404-x64@verified":                      "24.04",
		"ghcr.io/cirruslabs/ubuntu-runner-arm64:latest": "",
		"ghcr.io/actions/actions-runner:latest":         "",
		"ghcr.io/example/notubuntu:24.04":               "",
	} {
		if got := ImageUbuntuVersion(image); got != want {
			t.Errorf("ImageUbuntuVersion(%q) = %q, want %q", image, got, want)
		}
	}

	tier := Tier{Provider: ProviderTart, GuestOS: GuestLinux, Image: "ghcr.io/cirruslabs/ubuntu-runner-arm64:24.04"}
	if got := tier.Platform(); got.Arch != ArchARM64 || got.OSVersion != "24.04" {
		t.Errorf("a tart Linux tier on the pinned runner image reads as %+v, want arm64 on 24.04", got)
	}
}
