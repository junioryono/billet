package config

import "testing"

// TWO RELEASES SIDE BY SIDE ARE BOTH READ, so an image naming two claims
// neither, and a tier on such an image is not given the release its name claims.
func TestTwoAdjacentReleasesAreBothReadAndClaimNeither(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/acme/ubuntu-2204:ubuntu-2404": "",
		"ghcr.io/acme/ubuntu-2204-ubuntu-2404": "",
		"ghcr.io/acme/ubuntu-2404:ubuntu-2404": "24.04",
		"ghcr.io/acme/ubuntu-2204-x64:24.04":   "",
	} {
		if got := ImageUbuntuVersion(image); got != want {
			t.Errorf("ImageUbuntuVersion(%q) = %q, want %q", image, got, want)
		}
	}

	if got := ImageMacOSVersion("ghcr.io/acme/macos-15:macos-26"); got != "" {
		t.Errorf("ImageMacOSVersion of two adjacent releases = %q, want none", got)
	}

	tier := Tier{Label: "billet-4vcpu-ubuntu-2404", Provider: ProviderDocker, GuestOS: GuestLinux,
		Image: "ghcr.io/acme/ubuntu-2204-x64:24.04"}
	if got := tier.Platform().OSVersion; got != "" {
		t.Errorf("an image naming two releases took its label's: OSVersion = %q, want none", got)
	}
}
