package app

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/store/ceph"
)

// THE STORE'S GOLDENS ARE THE PROVIDER'S, FIELD FOR FIELD: what published each, its
// generations and clones, and whether its disk and files are there, so a reclaim sweep
// reading the provider's list reads what the pool holds.
func TestTheStoresGoldensAreTranslatedFieldForField(t *testing.T) {
	t.Parallel()

	disks := goldenDisksOf([]ceph.Golden{
		{
			Builder: "4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0", Disk: true, Shared: true,
			Meta: map[string]string{
				"deployment": "dep-1", "node": "dep-1/ubuntu-01", "snapshot": "gold-1",
				"scope": "repository:acme/app", "builder": "4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0",
			},
			Generations: []string{"g20261021030405"}, Children: []string{"billet-cache/billet-fork"},
		},
		{Builder: "0123456789abcdef0123456789abcdef"},
	})

	if len(disks) != 2 {
		t.Fatalf("goldenDisksOf answered %d goldens, want 2", len(disks))
	}

	got := disks[0]
	if got.Builder != "4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0" || got.Deployment != "dep-1" ||
		got.Node != "dep-1/ubuntu-01" || got.Snapshot != "gold-1" || got.Scope != "repository:acme/app" ||
		!got.Disk || !got.Shared || !slices.Equal(got.Generations, []string{"g20261021030405"}) ||
		!slices.Equal(got.Children, []string{"billet-cache/billet-fork"}) {
		t.Errorf("the first golden became %+v", got)
	}

	if bare := disks[1]; bare.Disk || bare.Shared || bare.Deployment != "" {
		t.Errorf("a golden with nothing recorded became %+v", bare)
	}
}
