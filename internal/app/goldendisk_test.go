package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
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
			Generations: []string{"g20261021030405"}, Children: []string{"billet-cache/billet-fork"}, Read: true,
		},
		{Builder: "0123456789abcdef0123456789abcdef", Read: true},
		{Builder: "fedcba9876543210fedcba9876543210", Disk: true},
	})

	if len(disks) != 3 {
		t.Fatalf("goldenDisksOf answered %d goldens, want 3", len(disks))
	}

	if unreadable := disks[2]; !unreadable.Disk || unreadable.Read || !disks[0].Read {
		t.Errorf("an unreadable golden became %+v, and a readable one %+v", unreadable, disks[0])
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

// A RECLAIM THE STORE REFUSED AS STILL OPEN IS THE PROVIDER'S ErrGoldenInUse, which a
// caller asks again; a retired name is ErrGoldenRetired, which asking again never
// changes; any other refusal stays what it was.
func TestAReclaimOfAGoldenStillOpenIsInUse(t *testing.T) {
	t.Parallel()

	open := fmt.Errorf("ceph: %w: billet-cache/golden-x is mapped by client.1", ceph.ErrGoldenOpen)
	if err := reclaimRefusal(open); !errors.Is(err, provider.ErrGoldenInUse) || !errors.Is(err, ceph.ErrGoldenOpen) {
		t.Errorf("reclaimRefusal(open) = %v, want ErrGoldenInUse wrapping the store's", err)
	}

	unknown := errors.New("ceph: could not tell whether anything has billet-cache/golden-x open")
	if err := reclaimRefusal(unknown); errors.Is(err, provider.ErrGoldenInUse) || !errors.Is(err, unknown) {
		t.Errorf("reclaimRefusal(could not tell) = %v, want it unchanged", err)
	}

	retired := fmt.Errorf("ceph: %w: the golden of lease x was reclaimed", ceph.ErrGoldenRetired)
	if err := reclaimRefusal(retired); !errors.Is(err, provider.ErrGoldenRetired) ||
		errors.Is(err, provider.ErrGoldenInUse) {
		t.Errorf("reclaimRefusal(retired) = %v, want ErrGoldenRetired alone", err)
	}

	if err := reclaimRefusal(nil); err != nil {
		t.Errorf("reclaimRefusal(nil) = %v", err)
	}
}

// AND THE NODE'S DISK ANSWERS THROUGH IT: a Firecracker node's root disk, over an rbd
// that says something has the golden mapped, refuses as ErrGoldenInUse, so the
// translation is the method a node calls and not the store's, promoted beside it.
//
// NOT PARALLEL: it writes an executable and runs it, which a parallel test's fork can
// find still open for writing.
func TestTheNodesDiskReclaimsThroughTheTranslation(t *testing.T) {
	rbd := filepath.Join(t.TempDir(), "rbd")

	script := `#!/bin/sh
for word in "$@"; do last2="$last1"; last1="$word"; done
case "$*" in
*"lock ls"*) echo '[]' ;;
*"image-meta get"*golden-share-lock*) echo dep-1 ;;
*"image-meta list"*) echo '{"billet.golden.deployment":"dep-1"}' ;;
*" status "*) echo '{"watchers":[{"address":"192.0.2.1:0/1","client":7}]}' ;;
*"trash list"*) echo '[]' ;;
*) exit 0 ;;
esac
`
	if err := forkSafeWriteFile(rbd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	client, err := ceph.New(config.CephConfig{User: "site-reader", ImagePool: "billet-images",
		CachePool: "billet-cache"}, ceph.WithBinary(rbd), ceph.WithCephBinary(rbd))
	if err != nil {
		t.Fatal(err)
	}

	disk, ok := FirecrackerRootDisk(client).(firecracker.GoldenFileStore)
	if !ok {
		t.Fatal("a Firecracker node's root disk keeps no golden files")
	}

	err = disk.ReclaimGolden(t.Context(), "0123456789abcdef0123456789abcdef", "dep-1")
	if !errors.Is(err, provider.ErrGoldenInUse) || !strings.Contains(err.Error(), "client.7") {
		t.Fatalf("ReclaimGolden of a mapped golden = %v, want ErrGoldenInUse naming who maps it", err)
	}

	// AND A NAME A RECLAIM RETIRED, asked before a capture pauses its guest and again as
	// it publishes, is in use in the provider's words too.
	root, ok := FirecrackerRootDisk(client).(firecracker.GoldenRootDisk)
	if !ok {
		t.Fatal("a Firecracker node's root disk keeps no goldens")
	}

	golden := "golden-0123456789abcdef0123456789abcdef"

	if err := root.GoldenNameFree(t.Context(), golden); !errors.Is(err, provider.ErrGoldenRetired) ||
		errors.Is(err, provider.ErrGoldenInUse) {
		t.Errorf("GoldenNameFree of a retired name = %v, want ErrGoldenRetired alone", err)
	}

	meta := map[string]string{
		"deployment": "dep-1", "node": "n", "snapshot": "s", "scope": "repository:a/b",
		"builder": "0123456789abcdef0123456789abcdef",
	}

	// THE GENERATION A CAPTURE NAMES IS ONE THE STORE'S GRAMMAR READS (#1267): the provider
	// records it as the disk named it, and the store refuses any other.
	generation := client.NameGeneration(time.Date(2026, 12, 2, 9, 22, 12, 0, time.UTC))
	if g, ok := ceph.ParseGeneration(generation); !ok || g.Name != generation {
		t.Fatalf("NameGeneration answered %q, which the store does not read as a generation", generation)
	}

	if _, err := root.PublishRoot(t.Context(), "billet-0123456789abcdef0123456789abcdef", golden, generation,
		meta); !errors.Is(err, provider.ErrGoldenRetired) {
		t.Errorf("PublishRoot of a retired name = %v, want ErrGoldenRetired", err)
	}
}

// A GENERATION THE STORE FOUND ALREADY TAKEN IS THE PROVIDER'S ErrGenerationTaken (#1267),
// which a capture reads to stop naming a snapshot it did not create.
func TestATakenGenerationIsTheProvidersWord(t *testing.T) {
	t.Parallel()

	err := reclaimRefusal(fmt.Errorf("%w: rbd: (17) File exists", ceph.ErrGenerationTaken))
	if !errors.Is(err, firecracker.ErrGenerationTaken) {
		t.Fatalf("reclaimRefusal = %v, want the provider's ErrGenerationTaken", err)
	}
}
