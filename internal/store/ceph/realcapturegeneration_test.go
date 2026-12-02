//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A CAPTURE'S GENERATION ON A REAL CLUSTER (#1267), through the client billet runs:
//
//   - taken on a builder's clone the kernel maps (its exclusive lock held), and a second
//     create of it answers EEXIST by rbd's exit status;
//   - removed by its exact name without blocklisting the host's kernel client, its device
//     still writable after, and found absent on the clone's listing;
//   - found absent on the pool's and the trash's listings once the clone itself is gone;
//   - and a clone moved to the trash carrying one, which `trash rm` refuses, emptied of it
//     by the purge's removal through the entry's id and then deleted.
//
// Opt-in, as root, because it writes to a pool and maps a device: BILLET_REAL_CEPH_CAPTURE=1,
// with BILLET_CEPH_RBD naming the rbd command, BILLET_CEPH_IMAGE_POOL and
// BILLET_CEPH_CACHE_POOL the pools (the image pool is only named) and BILLET_CEPH_USER the
// client, which may create and remove images in the cache pool.
func TestARealCapturesGenerationIsRemovedByItsExactName(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CAPTURE") != "1" {
		t.Skip("BILLET_REAL_CEPH_CAPTURE is unset; this test writes to a real Ceph pool and maps a device")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{User: os.Getenv("BILLET_CEPH_USER"), CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
		ImagePool: os.Getenv("BILLET_CEPH_IMAGE_POOL")}

	rbd := func(args ...string) (string, error) {
		out, err := exec.CommandContext(t.Context(), bin, append([]string{"--id", cfg.User}, args...)...).
			CombinedOutput()

		return strings.TrimSpace(string(out)), err
	}

	must := func(args ...string) string {
		t.Helper()

		out, err := rbd(args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return out
	}

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	name, image := realBuilderClone(t, cfg.CachePool)

	must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		// A RUN THAT STOPPED WITH THE CLONE IN THE TRASH brings it back to be removed.
		if out, err := exec.CommandContext(ctx, bin, "--id", cfg.User, "--format", "json", "trash", "ls",
			cfg.CachePool).Output(); err == nil {
			var entries []struct{ ID, Name string }
			if json.Unmarshal(out, &entries) == nil {
				for _, e := range entries {
					if e.Name == name {
						_ = exec.CommandContext(ctx, bin, "--id", cfg.User, "trash", "restore", "-p", cfg.CachePool,
							e.ID).Run()
					}
				}
			}
		}

		for _, args := range [][]string{{"device", "unmap", image}, {"snap", "purge", image}, {"rm", image}} {
			if out, err := exec.CommandContext(ctx, bin, append([]string{"--id", cfg.User}, args...)...).
				CombinedOutput(); err != nil {
				t.Logf("cleanup: rbd %v: %v: %s", args, err, out)
			}
		}
	})

	// MAPPED AND WRITTEN, so the kernel client holds the clone's exclusive lock, as a
	// paused builder's does.
	device := must("device", "map", image)
	if err := os.WriteFile(device, make([]byte, 1<<20), 0); err != nil {
		t.Fatalf("write %s: %v", device, err)
	}

	generation := c.NameGeneration(time.Now())
	must("snap", "create", image+"@"+generation)

	// A SECOND CREATE, THROUGH THE CLIENT, answers EEXIST by rbd's exit status.
	if _, err := c.rbdCmd(t.Context(), false, noBlocklist("snap", "create", image+"@"+generation)...); err == nil ||
		!isFileExists(err) {
		t.Errorf("a second create of %s through the client answered %v, which isFileExists does not read as taken",
			generation, err)
	}

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Fatalf("RemoveRootGeneration of a generation the clone carries: %v", err)
	}

	if snaps := realSnapshotNames(t, must("--format", "json", "snap", "ls", image)); len(snaps) != 0 {
		t.Fatalf("the clone still carries %v", snaps)
	}

	// THE KERNEL CLIENT KEPT ITS DEVICE: still written to after the removal.
	if err := os.WriteFile(device, make([]byte, 1<<20), 0); err != nil {
		t.Errorf("the device is not writable after the generation's removal: %v", err)
	}

	// ABSENT ON THE CLONE'S OWN LISTING.
	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Errorf("RemoveRootGeneration of a generation already gone: %v", err)
	}

	// A CLONE MOVED TO THE TRASH CARRYING ONE: its `trash rm` refused, then emptied by the
	// purge's removal through the entry's id, and deleted.
	must("snap", "create", image+"@"+generation)
	must("device", "unmap", device)
	must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

	id := realTrashID(t, must("--format", "json", "trash", "ls", cfg.CachePool), name)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err == nil {
		t.Error("RemoveRootGeneration found a generation gone while its clone sits in the trash carrying it")
	}

	if out, err := rbd("--rbd_blocklist_on_break_lock", "false", "trash", "rm", cfg.CachePool+"/"+id); err == nil {
		t.Fatalf("trash rm of a clone carrying a snapshot succeeded: %s", out)
	}

	removed, err := c.removeTrashedGenerations(t.Context(), name, id)
	if err != nil || !removed {
		t.Fatalf("removeTrashedGenerations = %t, %v, want the generation removed", removed, err)
	}

	must("--rbd_blocklist_on_break_lock", "false", "trash", "rm", cfg.CachePool+"/"+id)

	// GONE FROM THE POOL AND THE TRASH: absent on both listings' proof.
	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Errorf("RemoveRootGeneration on a clone gone from the pool and the trash: %v", err)
	}
}

// realBuilderClone is a builder's clone name of a fresh lease, and its spec in pool.
func realBuilderClone(t *testing.T, pool string) (string, string) {
	t.Helper()

	lease := make([]byte, 16)
	if _, err := rand.Read(lease); err != nil {
		t.Fatal(err)
	}

	name := "billet-" + hex.EncodeToString(lease)

	return name, pool + "/" + name
}

// realSnapshotNames reads `rbd snap ls --format json`.
func realSnapshotNames(t *testing.T, out string) []string {
	t.Helper()

	var snaps []struct {
		Name string `json:"name"`
	}

	if err := json.Unmarshal([]byte(out), &snaps); err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(snaps))
	for _, s := range snaps {
		names = append(names, s.Name)
	}

	return names
}

// realTrashID is the trash's id for name, from `rbd trash ls --format json`.
func realTrashID(t *testing.T, out, name string) string {
	t.Helper()

	var entries []struct{ ID, Name string }
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if e.Name == name {
			return e.ID
		}
	}

	t.Fatalf("the trash does not hold %s: %s", name, out)

	return ""
}
