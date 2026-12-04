//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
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
//   - a clone moved to the trash carrying one is could-not-tell, not absent, and its
//     `trash rm` exits 39, which the purge reads as a child holding it (#1282);
//   - and found absent on the pool's and the trash's listings once the clone is gone.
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
		out, err := realRBD(t.Context(), bin, cfg.User, args...)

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
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()

		realRemoveClone(ctx, t, bin, cfg, name)
	})

	// MAPPED AND WRITTEN, so the kernel client holds the clone's exclusive lock, as a
	// paused builder's does.
	device := must("device", "map", image)
	if err := os.WriteFile(device, make([]byte, 1<<20), 0); err != nil {
		t.Fatalf("write %s: %v", device, err)
	}

	generation := c.NameGeneration(time.Now())
	must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+generation)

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

	// A CLONE MOVED TO THE TRASH CARRYING ONE: could-not-tell, and its delete refused with
	// the status the purge reads as a child holding it.
	must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+generation)
	must("device", "unmap", device)
	must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

	id := realTrashID(t, must("--format", "json", "trash", "ls", cfg.CachePool), name)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err == nil ||
		!strings.Contains(err.Error(), "is in the trash (listing 1) and may still hold") {
		t.Errorf("RemoveRootGeneration with its clone in the trash carrying it = %v, want could-not-tell", err)
	}

	if _, err := c.rbdCmd(t.Context(), false, noBlocklist("trash", "rm", cfg.CachePool+"/"+id)...); err == nil ||
		!isImageNotEmpty(err) {
		t.Errorf("trash rm of a clone carrying a snapshot answered %v, not the status the purge holds it by", err)
	}

	// GONE FROM THE POOL AND THE TRASH: absent on both listings' proof.
	realRemoveClone(t.Context(), t, bin, cfg, name)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Errorf("RemoveRootGeneration on a clone gone from the pool and the trash: %v", err)
	}
}

// realRemoveClone removes the test's clone name wherever it is, the trash included, and
// fails the test unless both listings then leave it out.
func realRemoveClone(ctx context.Context, t *testing.T, bin string, cfg config.CephConfig, name string) {
	t.Helper()

	rbd := func(args ...string) ([]byte, error) {
		return realRBD(ctx, bin, cfg.User, args...)
	}

	image := cfg.CachePool + "/" + name

	if out, err := rbd("--format", "json", "trash", "ls", cfg.CachePool); err != nil {
		t.Errorf("cleanup: list the trash: %v: %s", err, out)
	} else {
		var entries []struct{ ID, Name string }
		if err := json.Unmarshal(out, &entries); err != nil {
			t.Errorf("cleanup: read the trash: %v", err)
		}

		for _, e := range entries {
			if e.Name == name {
				if out, err := rbd("trash", "restore", "-p", cfg.CachePool, e.ID); err != nil {
					t.Errorf("cleanup: restore %s from the trash: %v: %s", e.ID, err, out)
				}
			}
		}
	}

	// UNMAPPED FIRST, AND NOTHING FURTHER IF IT WILL NOT GO: a lock an interrupted unmap
	// left would be broken by what follows, and breaking one blocklists the host's kernel
	// client, which every mapped device on the host shares. Nothing here breaks a lock.
	if _, err := rbd("device", "unmap", image); err != nil && !strings.Contains(err.Error(), "not mapped") &&
		!strings.Contains(err.Error(), "Invalid argument") && !strings.Contains(err.Error(), "No such file") {
		t.Errorf("cleanup: %s would not unmap, so it is left for a person: %v", image, err)

		return
	}

	for _, args := range [][]string{{"snap", "purge", image}, {"rm", image}} {
		if _, err := rbd(append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)...); err != nil &&
			!strings.Contains(err.Error(), "No such file") {
			t.Logf("cleanup: rbd %v: %v", args, err)
		}
	}

	// GONE, READ FROM BOTH LISTINGS WHOLE: a listing that does not decode proves nothing.
	var (
		pool  []string
		trash []struct{ ID, Name string }
	)

	poolOut, err := rbd("--format", "json", "ls", cfg.CachePool)
	if err == nil {
		err = json.Unmarshal(poolOut, &pool)
	}

	trashOut, trashErr := rbd("--format", "json", "trash", "ls", cfg.CachePool)
	if trashErr == nil {
		trashErr = json.Unmarshal(trashOut, &trash)
	}

	if err != nil || trashErr != nil || pool == nil || trash == nil || slices.Contains(pool, name) ||
		slices.ContainsFunc(trash, func(e struct{ ID, Name string }) bool { return e.Name == name }) {
		t.Errorf("cleanup: %s is still in the pool or the trash, or could not be told (%v, %v)", name, err, trashErr)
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

// realRBD runs rbd as user, answering its standard output, and its standard error inside
// the error. NEVER THE TWO ON ONE PIPE: rbd 20.2.0 wrote only the first 65,536 bytes of a
// listing to a pipe that held its standard error too (`rbd trash ls --format json` of a
// pool of 2,346 entries, 180,850 bytes; measured on the reference node, 2026-12-02), as
// billet's own runner keeps them apart (execRunner).
func realRBD(ctx context.Context, bin, user string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, append([]string{"--id", user}, args...)...)

	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}
