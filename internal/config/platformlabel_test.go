package config

import "testing"

// A TIER WHOSE IMAGES NAME NO RELEASE TAKES ITS NAME'S (#965): the runner
// container names none, and `billet init` labels a docker tier with the release
// it knows the container boots, so `billet migrate workflows` can choose it for
// `ubuntu-24.04`. An image that does name one is not overruled by the name.
func TestATiersReleaseFallsBackToItsName(t *testing.T) {
	for name, tc := range map[string]struct {
		tier Tier
		want string
	}{
		"the runner container under a generated label": {
			Tier{Label: "billet-2vcpu-ubuntu-2404", Provider: ProviderDocker, GuestOS: GuestLinux,
				Image: "ghcr.io/actions/actions-runner:latest"}, "24.04"},
		"a runs_on naming the release": {
			Tier{Label: "home", RunsOn: "billet-2vcpu-ubuntu-2204", Provider: ProviderDocker, GuestOS: GuestLinux,
				Image: "ghcr.io/actions/actions-runner:latest"}, "22.04"},
		"an image naming its own release over the label's": {
			Tier{Label: "billet-2vcpu-ubuntu-2404", Provider: ProviderDocker, GuestOS: GuestLinux,
				Image: "ubuntu:22.04"}, "22.04"},
		"a label naming nothing": {
			Tier{Label: "billet-2vcpu", Provider: ProviderDocker, GuestOS: GuestLinux,
				Image: "ghcr.io/actions/actions-runner:latest"}, ""},
		"a macOS label": {
			Tier{Label: "billet-6vcpu-macos-26", Provider: ProviderTart, GuestOS: GuestMacOS,
				Image: "our-mac"}, "26"},
	} {
		if got := tc.tier.Platform().OSVersion; got != tc.want {
			t.Errorf("%s: OSVersion = %q, want %q", name, got, tc.want)
		}
	}
}
