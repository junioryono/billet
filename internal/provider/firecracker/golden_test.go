package firecracker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// A SNAPSHOT ALREADY VISIBLE KEEPS ITS DISK. A sync that fails after the published
// directory was renamed into place leaves a snapshot a restore can find, so its disk
// stays published for that restore to clone; the failure is reported as not durable.
func TestACaptureVisibleButNotDurableKeepsItsDisk(t *testing.T) {
	t.Parallel()

	for _, which := range []string{"the published snapshot", "the snapshot store"} {
		t.Run(which, func(t *testing.T) {
			t.Parallel()

			var h *harness

			failing := errors.New("input/output error")
			h = newHarness(t, withDurability(
				func(f *os.File) error { return f.Sync() },
				func(dir string) error {
					// THE STORE, AND THE DIRECTORY ABOVE IT: the two syncs after the rename.
					store := h.p.snapshotsDir()
					if (which == "the published snapshot" && dir == store) ||
						(which == "the snapshot store" && dir == filepath.Dir(store)) {
						if _, err := os.Lstat(filepath.Join(store, "gold-1")); err == nil {
							return failing
						}
					}

					return syncDirectory(dir)
				}))
			h.launchGolden(t)

			h.disk.mu.Lock()
			h.disk.components = []string{"codex"}
			h.disk.mu.Unlock()

			evidence, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
			if !errors.Is(err, errPublishedNotDurable) || !errors.Is(err, failing) {
				t.Fatalf("Capture = %v, want the sync's failure reported as not durable", err)
			}

			// A VISIBLE SNAPSHOT'S EVIDENCE COMES WITH THE ERROR, because a restore can
			// already find it, and with it what its generation carries (#1230), which the
			// plane records once with that evidence.
			if want := h.capturedEvidence(t); restoreEvidence(evidence) != want || !carries(evidence, "codex") {
				t.Errorf("Capture answered the evidence %+v with the error, want %+v", evidence, want)
			}

			if _, err := os.Lstat(filepath.Join(h.p.snapshotsDir(), "gold-1")); err != nil {
				t.Fatalf("the snapshot is not published: %v", err)
			}

			published, withdrawn, _ := h.disk.goldenCalls()
			if len(published) != 1 || len(withdrawn) != 0 {
				t.Errorf("the disk was published %v and withdrawn %v, want it kept for the published snapshot",
					published, withdrawn)
			}
		})
	}
}

// The value ceph.GoldenPrefix holds. Asserted as a literal because importing it is
// forbidden here, and the store asserts the same literal: a drift would publish a
// golden under a name the trash purge or the orphan report treats as its own.
func TestTheGoldenDiskPrefixMatchesTheStoreSpelling(t *testing.T) {
	t.Parallel()

	if goldenDiskPrefix != "golden-" {
		t.Errorf("goldenDiskPrefix is %q, and the store publishes goldens as golden-*", goldenDiskPrefix)
	}
}

// plainDisk is a root disk that keeps no goldens: only RootDisk's methods.
type plainDisk struct{ RootDisk }

// A CAPTURE THAT COULD NOT PUBLISH ITS SYSTEM DISK STOPS NO GUEST: a disk that keeps
// no goldens and a jail launched before billet recorded what it booted are each
// refused before the pause, with nothing flushed or published.
func TestACaptureThatCannotPublishItsDiskLeavesTheGuestRunning(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		snapshot string
		stage    func(t *testing.T, h *harness)
		want     string
	}{
		{
			name: "a disk that keeps no goldens", snapshot: "gold-1",
			stage: func(_ *testing.T, h *harness) { h.p.disk = plainDisk{h.disk} },
			want:  "cannot keep a golden's system disk",
		},
		{
			name: "a jail launched before billet recorded what it booted", snapshot: "gold-1",
			stage: func(t *testing.T, h *harness) {
				t.Helper()

				if err := os.WriteFile(h.p.jailFor(theInstance).shapeFile(),
					fmt.Appendf(nil, `{"vcpus":2,"memory_bytes":2147483648,"golden_build":true,"drive_slots":%d}`+"\n",
						provider.MaxVolumes), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "before billet recorded what it booted",
		},
		{
			name: "a golden build launched with another count of cache drive slots", snapshot: "gold-1",
			stage: func(t *testing.T, h *harness) {
				t.Helper()

				path := h.p.jailFor(theInstance).shapeFile()

				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}

				var shape guestShape
				if err := json.Unmarshal(raw, &shape); err != nil {
					t.Fatal(err)
				}

				if shape.DriveSlots != provider.MaxVolumes {
					t.Fatalf("a golden build's launch recorded %d drive slots, want %d", shape.DriveSlots,
						provider.MaxVolumes)
				}

				shape.DriveSlots = 0

				if raw, err = json.Marshal(shape); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "launch the golden build again",
		},
		{
			name: "a golden name the store is still removing", snapshot: "gold-1",
			stage: func(_ *testing.T, h *harness) {
				h.disk.mu.Lock()
				h.disk.nameErr = fmt.Errorf("%w: a golden of this builder was reclaimed", provider.ErrGoldenInUse)
				h.disk.mu.Unlock()
			},
			want: "a golden of this builder was reclaimed",
		},
		{
			name: "a builder whose generation was reaped", snapshot: "gold-1",
			stage: func(_ *testing.T, h *harness) {
				h.disk.mu.Lock()
				h.disk.sourceErr = errors.New("the generation ubuntu@g1 that billet-x was cloned from was reaped")
				h.disk.mu.Unlock()
			},
			want: "was reaped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launchGolden(t)
			tc.stage(t, h)

			_, err := h.p.Capture(t.Context(), theInstance, tc.snapshot, theScope)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Capture = %v, want a refusal saying %q", err, tc.want)
			}

			if state := vmm.currentState(); state != stateRunning {
				t.Errorf("a refused capture left the guest %s, want it running", state)
			}

			h.mu.Lock()
			flushed := len(h.flushed)
			h.mu.Unlock()

			if published, _, _ := h.disk.goldenCalls(); len(published) != 0 || flushed != 0 {
				t.Errorf("a refused capture published %v and flushed %d devices", published, flushed)
			}
		})
	}
}

// A FAILED FLUSH PUBLISHES NOTHING. A disk whose writes are not all in the cluster is
// not the one the memory remembers, so it is never published as the golden's.
func TestACaptureWhoseFlushFailsPublishesNoDisk(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)
	h.flushErr = errors.New("input/output error")

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil ||
		!strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("Capture = %v, want the flush's failure", err)
	}

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 {
		t.Errorf("a disk that failed its flush was published: %v", published)
	}

	assertNoStaging(t, h)
}

// A PUBLICATION OF THE MEMORY THAT FAILS WITHDRAWS THE DISK, so the builder's teardown
// finds its clone and discards it, and a golden no snapshot names never stays; and a
// withdrawal that fails says the disk stayed published.
func TestACaptureWhoseMemoryIsNotPublishedWithdrawsItsDisk(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		withdrawErr error
		want        string
	}{
		{"withdrawn", nil, "already published"},
		{"left published", errors.New("rbd: rename refused"), "stays published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			// THE NAME IS TAKEN, so the memory's publication fails after the disk's.
			publish(t, h, "gold-1", 0o444)
			h.launchGolden(t)
			h.disk.withdrawErr = tc.withdrawErr

			evidence, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Capture = %v, want a failure saying %q", err, tc.want)
			}

			// NOTHING WAS PUBLISHED, so there is no evidence of it, withdrawn or not.
			if evidence != (provider.SnapshotEvidence{}) {
				t.Errorf("a capture whose snapshot was not published answered the evidence %+v", evidence)
			}

			ref := capturedDisk

			published, withdrawn, _ := h.disk.goldenCalls()
			if !slices.Equal(published, []string{theInstance + " -> " + ref}) ||
				!slices.Equal(withdrawn, []string{ref + " -> " + theInstance}) {
				t.Errorf("the disk was published %v and withdrawn %v, want it withdrawn back to "+
					"the builder's clone", published, withdrawn)
			}
		})
	}
}

// A RESTORE'S DISK IS THE ONE ITS SNAPSHOT NAMES, cloned from the golden, never the
// image the caller named; and the kernel is the one of the generation the golden was
// built from, though the tier names an alias for it.
func TestARestoreClonesTheDiskItsSnapshotNames(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	spec := aRestoreSpec()
	spec.Image = "ubuntu-2404-x64@" + VerifiedAlias

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), spec, "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	_, _, cloned := h.disk.goldenCalls()
	if !slices.Equal(cloned, []string{testGoldenDisk + " -> " + spec.Name}) {
		t.Errorf("the restore cloned %v, want the snapshot's system disk", cloned)
	}

	if from := h.disk.clonedFrom(); from != "" {
		t.Errorf("the restore also cloned an image-pool generation, %s", from)
	}

	h.disk.mu.Lock()
	asked := append([]string(nil), h.disk.kernelAsked...)
	h.disk.mu.Unlock()

	if !slices.Equal(asked, []string{aRestoreSpec().Image}) {
		t.Errorf("the restore looked up the kernels of %v, want the golden's own generation %s",
			asked, aRestoreSpec().Image)
	}
}

// A SNAPSHOT THAT NAMES NO DISK, OR ANOTHER IMAGE'S, IS REFUSED BEFORE ANYTHING IS
// CLAIMED: no jail, no clone, no VMM.
func TestARestoreOfAGoldenThatIsNotThisTiersIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		edit func(*compatibility)
	}{
		{"another image's golden", func(c *compatibility) { c.Image = "debian-12@g1" }},
		{"no system disk", func(c *compatibility) { c.Disk = "" }},
		{"no generation it was cloned from", func(c *compatibility) { c.Image = "" }},
		{"a generation with no image", func(c *compatibility) { c.Image = "@g1" }},
		{"another count of cache drive slots", func(c *compatibility) { c.DriveSlots = provider.MaxVolumes - 1 }},
		{"a golden that declared no cache drive slots", func(c *compatibility) { c.DriveSlots = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			dir := publish(t, h, "gold-1", 0o444)
			writeCompatibility(t, h, dir, tc.edit)

			_, _, err := h.restoreWith(t, "gold-1")
			if !errors.Is(err, errSnapshotIncompatible) {
				t.Fatalf("Restore = %v, want errSnapshotIncompatible", err)
			}

			if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
				t.Errorf("a refused restore cloned %v", cloned)
			}

			if _, err := os.Lstat(h.p.jailFor(aRestoreSpec().Name).dir()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused restore claimed a jail: %v", err)
			}
		})
	}
}
