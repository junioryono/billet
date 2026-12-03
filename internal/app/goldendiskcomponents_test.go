package app

import (
	"slices"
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
	if got := installedComponents(record, true); !slices.Equal(got, []string{"claude-code", "codex"}) {
		t.Errorf("a generation installing claude-code and codex of three left out carries %v", got)
	}

	leftOnly := ceph.GenerationComponents{LeftOut: []string{"claude-code"}, Installed: map[string]string{}}
	if got := installedComponents(leftOnly, true); got == nil || len(got) != 0 {
		t.Errorf("a generation that left claude-code out and installed nothing carries %v, want an empty list", got)
	}

	if got := installedComponents(ceph.GenerationComponents{}, false); got == nil || len(got) != 0 {
		t.Errorf("a generation that records nothing carries %v, want an empty list", got)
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
