package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/store/ceph"
)

// A GENERATION CARRIES WHAT BILLET INSTALLED INTO IT, NEVER WHAT ITS IMAGE LEFT OUT (#1230):
// a component left out and not accepted is no agent its guest runs, so its vendor's hosts
// are never added; a generation that records nothing carries nothing billet installed; and
// a ref naming no generation billet published has no record to read.
func TestAGenerationCarriesWhatBilletInstalledIntoIt(t *testing.T) {
	t.Parallel()

	record := ceph.GenerationComponents{
		LeftOut:   []string{"codex", "claude-code", "codeql"},
		Installed: map[string]string{"codex": "0.9", "claude-code": "1.0"},
	}
	if got, err := installedComponents(record, true); err != nil || !slices.Equal(got, []string{"claude-code", "codex"}) {
		t.Errorf("a generation installing claude-code and codex of three left out carries %v (%v)", got, err)
	}

	leftOnly := ceph.GenerationComponents{LeftOut: []string{"claude-code"}, Installed: map[string]string{}}
	if got, err := installedComponents(leftOnly, true); err != nil || got == nil || len(got) != 0 {
		t.Errorf("a generation that left claude-code out and installed nothing carries %v (%v), want an empty list",
			got, err)
	}

	if got, err := installedComponents(ceph.GenerationComponents{}, false); err != nil || got == nil || len(got) != 0 {
		t.Errorf("a generation that records nothing carries %v (%v), want an empty list", got, err)
	}

	// A RECORD WITH NO INSTALLED SET IS NOT ONE BILLET WROTE: could-not-tell, never nothing installed.
	noSet := ceph.GenerationComponents{LeftOut: []string{"codex"}}
	if got, err := installedComponents(noSet, true); err == nil || !strings.Contains(err.Error(), "no installed set") {
		t.Errorf("a record with no installed set answered %v (%v), want an error", got, err)
	}

	for ref, want := range map[string]bool{
		"ubuntu-2404-x64@g20260815041709": true,
		"ubuntu-2404-x64":                 false,
		"ubuntu-2404-x64@pinned":          false,
		"ubuntu-2404-x64@":                false,
	} {
		image, generation, ok := billetGeneration(ref)
		if ok != want || (ok && (image != "ubuntu-2404-x64" || generation != "g20260815041709")) {
			t.Errorf("%q split as %q, %q, %v; want a billet generation: %v", ref, image, generation, ok, want)
		}
	}
}
