package config

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// imageX64 and imageARM64 find an architecture named as a whole word of an image,
// so `ubuntu-2404-x64@verified` names one and `linux-x640` does not.
var (
	imageX64   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(x64|amd64|x86[-_]64)([^a-z0-9]|$)`)
	imageARM64 = regexp.MustCompile(`(?i)(^|[^a-z0-9])(arm64|aarch64)([^a-z0-9]|$)`)
	// imageUbuntu finds `ubuntu-2404`, `ubuntu-24.04` and `ubuntu:24.04` as whole
	// words of an image's name and tag, so `notubuntu-2404` and `ubuntu:24.04custom`
	// name none.
	imageUbuntu = regexp.MustCompile(`(?i)(^|[-_.:])ubuntu[-_.:]?(\d{2})\.?(\d{2})([-_.:]|$)`)
	// imageUbuntuTag finds an Ubuntu image released by its tag, as cirruslabs
	// names them: `ubuntu-runner-arm64:24.04`; `ubuntuless-runner:24.04` is not one.
	imageUbuntuTag = regexp.MustCompile(`(?i)^ubuntu([-_.][a-z0-9]+)*:(\d{2})\.(\d{2})([-_.][a-z0-9]+)*$`)
	// imageMacOS finds `macos-15` and `macos-26.5` as whole words.
	imageMacOS = regexp.MustCompile(`(?i)(^|[-_.:])macos[-_.:]?(\d{2})([-_.:]|$)`)
	// imageMacOSCodename finds each codename as a whole word, so `notventura`
	// names none.
	imageMacOSCodename = func() map[string]*regexp.Regexp {
		out := make(map[string]*regexp.Regexp, len(macOSCodenames))
		for name := range macOSCodenames {
			out[name] = regexp.MustCompile(`(?i)(^|[-_.:])` + regexp.QuoteMeta(name) + `([-_.:]|$)`)
		}

		return out
	}()
)

// macOSCodenames is the version of each macOS whose images are named for it rather
// than numbered, as the images billet's tart tiers boot are.
var macOSCodenames = map[string]string{
	"monterey": "12", "ventura": "13", "sonoma": "14", "sequoia": "15", "tahoe": "26", "golden-gate": "27",
}

// TierPlatform is what a tier's jobs run on, as far as its configuration fixes it:
// the architecture and the operating system's version, each empty where it does
// not. It is for a reader choosing a tier for somebody's workflow, which has to
// tell "not this" from "cannot tell", and it decides nothing about placement.
type TierPlatform struct {
	Arch      Arch
	OSVersion string
}

// Platform reads what this tier's configuration fixes.
//
// THE ARCHITECTURE IS THE TIER'S OWN WHERE IT NAMES ONE (ADR-022). Failing that it
// is arm64 where every way the tier can run is Apple silicon: a macOS guest, or tart
// alone. Failing that, it is what every image the tier can boot names; images that
// disagree, or one that names none, are unknown. A tier on a docker image with no
// such word runs on whatever the host is, and a config cannot say what that is.
func (t Tier) Platform() TierPlatform {
	images := t.images()

	return TierPlatform{Arch: t.platformArch(images), OSVersion: t.platformVersion(images)}
}

// images is every image this tier can boot, one per backend.
func (t Tier) images() []string {
	providers := t.AcceptableProviders()
	out := make([]string, 0, len(providers))
	for _, p := range providers {
		out = append(out, t.ImageFor(p))
	}

	return out
}

func (t Tier) platformArch(images []string) Arch {
	switch {
	case t.Arch != "":
		return t.Arch
	case t.GuestOS == GuestMacOS:
		return ArchARM64
	}

	providers := t.AcceptableProviders()
	if len(providers) > 0 && !slices.ContainsFunc(providers, func(p ProviderKind) bool { return p != ProviderTart }) {
		return ArchARM64
	}

	return onePerImage(images, imageArch)
}

func imageArch(image string) string {
	x64, arm := imageX64.MatchString(image), imageARM64.MatchString(image)
	switch {
	case x64 && !arm:
		return string(ArchX64)
	case arm && !x64:
		return string(ArchARM64)
	default:
		return ""
	}
}

// platformVersion is the release every image the tier can boot names, and when
// none names one, the release the tier's own `runs-on` name claims
// (`billet-2vcpu-ubuntu-2404`), as `billet init` writes it only for an image it
// knows boots that release: the runner container names none. Images that name
// two are not overruled by the name.
func (t Tier) platformVersion(images []string) string {
	read := imageUbuntuVersion
	switch t.GuestOS {
	case GuestMacOS:
		read = imageMacOSVersion
	case GuestWindows:
		return ""
	}

	if v := string(onePerImage(images, read)); v != "" {
		return v
	}
	for _, image := range images {
		if read(image) != "" {
			return ""
		}
	}

	return read(t.ScaleSetName())
}

// imageReleasePart is the part of an image reference that can name a release:
// its last path component, name and tag, with any digest or `@verified` taken
// off. A registry's host and port and a namespace are the publisher's, so
// `ubuntu:5000/acme/debian:trixie` and `ghcr.io/tahoe/macos-runner` name none.
func imageReleasePart(image string) string {
	part := image[strings.LastIndex(image, "/")+1:]
	part, _, _ = strings.Cut(part, "@")

	return part
}

// oneRelease is the release every candidate names, empty when there is none or
// two disagree: an image that claims two releases claims neither.
func oneRelease(candidates []string) string {
	var found string
	for _, c := range candidates {
		if found != "" && c != found {
			return ""
		}
		found = c
	}

	return found
}

func imageUbuntuVersion(image string) string {
	image = imageReleasePart(image)

	var candidates []string
	for _, m := range imageUbuntu.FindAllStringSubmatch(image, -1) {
		candidates = append(candidates, m[2]+"."+m[3])
	}
	if m := imageUbuntuTag.FindStringSubmatch(image); m != nil {
		candidates = append(candidates, m[2]+"."+m[3])
	}

	return oneRelease(candidates)
}

// ImageUbuntuVersion is the Ubuntu release an image's reference names ("24.04"),
// empty when it names none. `billet init` labels a tier by it, so a label and
// what `billet migrate workflows` reads of the same image never disagree.
func ImageUbuntuVersion(image string) string { return imageUbuntuVersion(image) }

// ImageMacOSVersion is the macOS release an image's reference names, by number
// or by codename ("26" for tahoe), empty when it names none or two.
func ImageMacOSVersion(image string) string { return imageMacOSVersion(image) }

func imageMacOSVersion(image string) string {
	image = imageReleasePart(image)

	var candidates []string
	for _, m := range imageMacOS.FindAllStringSubmatch(image, -1) {
		candidates = append(candidates, strconv.Itoa(mustTwoDigits(m[2])))
	}
	for name, re := range imageMacOSCodename {
		if re.MatchString(image) {
			candidates = append(candidates, macOSCodenames[name])
		}
	}

	return oneRelease(candidates)
}

// mustTwoDigits reads what the pattern already proved is two ASCII digits.
func mustTwoDigits(s string) int { return int(s[0]-'0')*10 + int(s[1]-'0') }

// onePerImage is what every image says, empty when they disagree or any says
// nothing, since a tier that may boot either cannot promise one. A silent image
// disagrees with any that speaks, so disagreement is the one test.
func onePerImage(images []string, read func(string) string) Arch {
	var out string
	for i, image := range images {
		got := read(image)
		if i > 0 && got != out {
			return ""
		}
		out = got
	}

	return Arch(out)
}
