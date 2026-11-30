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
		// A digest comes off before the tag is read, and a registry's port or a
		// namespace is the publisher's, never a release.
		"ghcr.io/cirruslabs/ubuntu-runner-arm64:24.04@sha256:0123": "24.04",
		"ubuntu:5000/acme/debian:trixie":                           "",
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

// A macOS RELEASE IS READ FROM THE IMAGE'S OWN NAME AND TAG, every codename
// cirruslabs has published, and a name and tag naming two claim neither.
func TestAMacOSImageNamesItsReleaseOnlyByItsOwnNameAndTag(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/cirruslabs/macos-tahoe-xcode:latest":   "26",
		"ghcr.io/cirruslabs/macos-ventura-xcode:latest": "13",
		"ghcr.io/cirruslabs/macos-monterey-base:latest": "12",
		"ghcr.io/cirruslabs/macos-tahoe-xcode:ventura":  "",
		"ghcr.io/tahoe/macos-runner:latest":             "",
	} {
		if got := ImageMacOSVersion(image); got != want {
			t.Errorf("ImageMacOSVersion(%q) = %q, want %q", image, got, want)
		}
	}
}
