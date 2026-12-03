//go:build linux

package ceph

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A BUILDER'S CLONE IN THE TRASH CARRYING ITS CAPTURE GENERATION, ON A REAL CLUSTER (#1282),
// through the client billet runs, on images this test makes and their own trash ids only:
//
//   - one carrying a generation and nothing else is claimed by a restore under this node's
//     name, its generation removed, and moved back to the trash under the same id, from which
//     `trash rm` deletes it;
//   - one whose generation a clone-v2 child reads is put back in the trash untouched, its
//     generation still in the user namespace (`snap rm` would have moved it to the trash
//     namespace rather than refuse, measured 2026-12-03).
//
// MEASURED BESIDE A LIVE NODE: the reference node's own purge deletes every `billet-*` entry it
// can, so an entry this test settled may be gone before its own `trash rm`. That is counted as
// the entry gone, on the trash's listing.
//
// Opt-in, as root: BILLET_REAL_CEPH_CAPTURE=1, with BILLET_CEPH_RBD, BILLET_CEPH_IMAGE_POOL,
// BILLET_CEPH_CACHE_POOL and BILLET_CEPH_USER, as TestARealCapturesGenerationIsRemovedByItsExactName.
func TestARealTrashedClonesGenerationIsSettledByAClaim(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CAPTURE") != "1" {
		t.Skip("BILLET_REAL_CEPH_CAPTURE is unset; this test writes to a real Ceph pool")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{User: os.Getenv("BILLET_CEPH_USER"), CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
		ImagePool: os.Getenv("BILLET_CEPH_IMAGE_POOL")}

	must := func(args ...string) string {
		t.Helper()

		out, err := realRBD(t.Context(), bin, cfg.User, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	c, err := New(cfg, WithBinary(bin), WithMapOwner("billet-real-test/"+t.Name()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	gen := c.NameGeneration(time.Now())

	t.Run("a generation alone", func(t *testing.T) {
		name, image := realBuilderClone(t, cfg.CachePool)

		must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")
		must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+gen)
		must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

		id := realTrashID(t, must("--format", "json", "trash", "ls", cfg.CachePool), name)
		t.Cleanup(func() { realRemoveByID(t, bin, cfg, id, name, c.trashClaimName(id)) })

		settled, err := c.settleCarriedGenerations(t.Context(), name, id)
		if err != nil || !settled {
			t.Fatalf("settleCarriedGenerations = %t, %v, want settled", settled, err)
		}

		_, err = realRBD(t.Context(), bin, cfg.User, "trash", "rm", cfg.CachePool+"/"+id)
		if listed := realTrashIDs(t, bin, cfg); slices.Contains(listed, id) {
			t.Fatalf("the settled entry %s is still in the trash after its trash rm (%v)", id, err)
		}
	})

	t.Run("a generation a child reads", func(t *testing.T) {
		name, image := realBuilderClone(t, cfg.CachePool)
		childName, child := realBuilderClone(t, cfg.CachePool)

		must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")
		must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+gen)
		must("clone", "--rbd-default-clone-format", "2", image+"@"+gen, child)

		// THE CHILD GOES FIRST, since its parent's generation cannot go while it reads it: once
		// here, and once more from the parent's own cleanup, which runs before this one.
		var childGone bool

		removeChild := func() {
			if childGone {
				return
			}

			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
			defer cancel()

			if out, err := realRBD(ctx, bin, cfg.User, "--rbd_blocklist_on_break_lock", "false", "rm", child); err != nil {
				t.Errorf("cleanup: remove the child %s: %v: %s", childName, err, out)

				return
			}

			childGone = true
		}
		t.Cleanup(removeChild)

		must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

		id := realTrashID(t, must("--format", "json", "trash", "ls", cfg.CachePool), name)
		t.Cleanup(func() {
			removeChild()
			realRemoveByID(t, bin, cfg, id, name, c.trashClaimName(id))
		})

		settled, err := c.settleCarriedGenerations(t.Context(), name, id)
		if err == nil || settled {
			t.Fatalf("settleCarriedGenerations of a generation a child reads = %t, %v, want refused", settled, err)
		}

		// PUT BACK UNTOUCHED: in the trash, its generation still the user namespace's.
		if !slices.Contains(realTrashIDs(t, bin, cfg), id) {
			t.Fatalf("the entry %s is not back in the trash", id)
		}

		var snaps []claimSnapshot
		if err := json.Unmarshal([]byte(must("--format", "json", "snap", "ls", "--all", "-p", cfg.CachePool,
			"--image-id", id)), &snaps); err != nil {
			t.Fatal(err)
		}

		if len(snaps) != 1 || snaps[0].Name != gen || snaps[0].Namespace.Type != "user" {
			t.Fatalf("the put-back entry carries %+v, want its generation untouched", snaps)
		}
	})
}

// realTrashIDs lists the cache pool's trash ids, read whole.
func realTrashIDs(t *testing.T, bin string, cfg config.CephConfig) []string {
	t.Helper()

	out, err := realRBD(t.Context(), bin, cfg.User, "--format", "json", "trash", "ls", cfg.CachePool)
	if err != nil {
		t.Fatalf("list the trash: %v", err)
	}

	var entries []struct{ ID, Name string }
	if err := json.Unmarshal(out, &entries); err != nil || entries == nil {
		t.Fatalf("read the trash: %v", err)
	}

	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}

	return ids
}

// realRemoveByID removes this test's image by its trash id, wherever it is: restored by that id
// if the trash holds it under one of this test's names, then its snapshots and itself by name.
// Nothing else is touched.
func realRemoveByID(t *testing.T, bin string, cfg config.CephConfig, id string, names ...string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	defer cancel()

	rbd := func(args ...string) ([]byte, error) { return realRBD(ctx, bin, cfg.User, args...) }

	if out, err := rbd("--format", "json", "trash", "ls", cfg.CachePool); err == nil {
		var entries []struct{ ID, Name string }
		if json.Unmarshal(out, &entries) == nil {
			for _, e := range entries {
				if e.ID == id && slices.Contains(names, e.Name) {
					if out, err := rbd("trash", "restore", "-p", cfg.CachePool, "--image-id", id); err != nil {
						t.Errorf("cleanup: restore %s: %v: %s", id, err, out)
					}
				}
			}
		}
	}

	for _, name := range names {
		image := cfg.CachePool + "/" + name
		for _, args := range [][]string{{"snap", "purge", image}, {"rm", image}} {
			if _, err := rbd(append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)...); err != nil &&
				!strings.Contains(err.Error(), "No such file") {
				t.Logf("cleanup: rbd %v: %v", args, err)
			}
		}
	}

	if slices.Contains(realTrashIDs(t, bin, cfg), id) {
		t.Errorf("cleanup: the trash still holds %s", id)
	}
}
