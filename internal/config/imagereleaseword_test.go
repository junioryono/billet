package config

import "testing"

// A RELEASE IS A WHOLE WORD, and an image naming two claims neither: a word that
// merely starts or ends with `ubuntu` or a codename, or a release with more
// letters after it, names nothing.
func TestAnImageReleaseIsAWholeWordAndOnlyOne(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/acme/ubuntuless-runner-arm64:24.04": "",
		"ghcr.io/acme/ubuntu:24.04custom":            "",
		"ghcr.io/acme/ubuntu-runner-arm64:24.04x":    "",
		"ghcr.io/acme/ubuntu-runner-arm64:24.04-1":   "24.04",
		"ghcr.io/acme/ubuntu-2204-x64:24.04":         "",
	} {
		if got := ImageUbuntuVersion(image); got != want {
			t.Errorf("ImageUbuntuVersion(%q) = %q, want %q", image, got, want)
		}
	}

	for image, want := range map[string]string{
		"ghcr.io/acme/macos-tahoe-xcode:macos-15": "",
		"ghcr.io/acme/macos-runner:notventura":    "",
		"ghcr.io/acme/macos-15-xcode:latest":      "15",
		"ghcr.io/acme/macos-golden-gate-base:27":  "27",
	} {
		if got := ImageMacOSVersion(image); got != want {
			t.Errorf("ImageMacOSVersion(%q) = %q, want %q", image, got, want)
		}
	}
}
