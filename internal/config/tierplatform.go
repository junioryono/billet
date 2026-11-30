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
	// imageUbuntu finds `ubuntu-2404`, `ubuntu-24.04` and `ubuntu:24.04` starting a
	// word; wordEnds then holds it to ending one, so `notubuntu-2404` and
	// `ubuntu:24.04custom` name none. The end is checked rather than matched, so
	// it is not consumed and `ubuntu-2204:ubuntu-2404` is read as the two it is.
	imageUbuntu = regexp.MustCompile(`(?i)(?:^|[-_.:])ubuntu[-_.:]?(\d{2})\.?(\d{2})`)
	// imageUbuntuTag finds an Ubuntu image released by its tag, as cirruslabs
	// names them: `ubuntu-runner-arm64:24.04`; `ubuntuless-runner:24.04` is not one.
	imageUbuntuTag = regexp.MustCompile(`(?i)^ubuntu([-_.][a-z0-9]+)*:(\d{2})\.(\d{2})([-_.][a-z0-9]+)*$`)
	// imageMacOS finds `macos-15` and `macos-26.5` starting a word.
	imageMacOS = regexp.MustCompile(`(?i)(?:^|[-_.:])macos[-_.:]?(\d{2})`)
	// imageMacOSCodename finds each codename starting a word, so `notventura`
	// names none.
	imageMacOSCodename = func() map[string]*regexp.Regexp {
		out := make(map[string]*regexp.Regexp, len(macOSCodenames))
		for name := range macOSCodenames {
			out[name] = regexp.MustCompile(`(?i)(?:^|[-_.:])` + regexp.QuoteMeta(name))
		}

		return out
	}()
)

// wordEnds reports whether a match ending at end ends a word of s.
func wordEnds(s string, end int) bool {
	return end == len(s) || strings.ContainsRune("-_.:", rune(s[end]))
}

// wordMatches is every match of re in s that ends a word, each as its submatches.
func wordMatches(re *regexp.Regexp, s string) [][]string {
	var out [][]string
	for _, loc := range re.FindAllStringSubmatchIndex(s, -1) {
		if !wordEnds(s, loc[1]) {
			continue
		}

		m := make([]string, len(loc)/2)
		for i := range m {
			if loc[2*i] >= 0 {
				m[i] = s[loc[2*i]:loc[2*i+1]]
			}
		}
		out = append(out, m)
	}

	return out
}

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
	candidates := imageUbuntuReleases
	switch t.GuestOS {
	case GuestMacOS:
		candidates = imageMacOSReleases
	case GuestWindows:
		return ""
	}

	read := func(image string) string { return oneRelease(candidates(image)) }
	if v := string(onePerImage(images, read)); v != "" {
		return v
	}

	// AN IMAGE THAT NAMES ANY RELEASE, even two, is not overruled by the name.
	for _, image := range images {
		if len(candidates(image)) > 0 {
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

// imageUbuntuReleases is every Ubuntu release an image's reference names as a
// whole word, two that disagree included.
func imageUbuntuReleases(image string) []string {
	image = imageReleasePart(image)

	var candidates []string
	for _, m := range wordMatches(imageUbuntu, image) {
		candidates = append(candidates, m[1]+"."+m[2])
	}
	if m := imageUbuntuTag.FindStringSubmatch(image); m != nil {
		candidates = append(candidates, m[2]+"."+m[3])
	}

	return candidates
}

func imageUbuntuVersion(image string) string { return oneRelease(imageUbuntuReleases(image)) }

// ImageUbuntuVersion is the Ubuntu release an image's reference names ("24.04"),
// empty when it names none. `billet init` labels a tier by it, so a label and
// what `billet migrate workflows` reads of the same image never disagree.
func ImageUbuntuVersion(image string) string { return imageUbuntuVersion(image) }

// ImageMacOSVersion is the macOS release an image's reference names, by number
// or by codename ("26" for tahoe), empty when it names none or two.
func ImageMacOSVersion(image string) string { return imageMacOSVersion(image) }

// imageMacOSReleases is every macOS release an image's reference names as a
// whole word, by number or codename, two that disagree included.
func imageMacOSReleases(image string) []string {
	image = imageReleasePart(image)

	var candidates []string
	for _, m := range wordMatches(imageMacOS, image) {
		candidates = append(candidates, strconv.Itoa(mustTwoDigits(m[1])))
	}
	for name, re := range imageMacOSCodename {
		if len(wordMatches(re, image)) > 0 {
			candidates = append(candidates, macOSCodenames[name])
		}
	}

	return candidates
}

func imageMacOSVersion(image string) string { return oneRelease(imageMacOSReleases(image)) }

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
