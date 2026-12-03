//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A CLONE IN THE TRASH CARRYING A CAPTURE GENERATION, ON A REAL CLUSTER (#1282), through the client
// billet runs, on images this test makes and their own trash ids only:
//
//   - one carrying a generation and nothing else is claimed by a restore under this client's
//     name, marked, its generation removed, unmarked and moved back to the trash under the same
//     id and its claim's name, from which `trash rm` deletes it;
//   - one whose generation a clone-v2 child reads is returned to the trash untouched, under its
//     claim's name and unmarked, its generation still the user namespace's (`snap rm` would have
//     moved it to the trash namespace rather than refuse, measured 2026-12-03).
//
// BESIDE A LIVE NODE: a builder's clone must be named `billet-<lease>` to be settled, a name every
// node's purge takes, so the reference node's own purge is a third racer here: before the claim
// its `trash rm` is refused with 39 as this test's is, and after the claim it may delete the
// settled entry first, which is counted gone on the trash's listing. The child is `claimtest-`,
// which no purge takes.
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

	c, err := New(cfg, WithBinary(bin), WithClaimOwner("billet-real-test/"+t.Name()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	gen := c.NameGeneration(time.Now())

	// made creates a builder's clone of this test's own, a fresh lease's, registers its removal
	// at once by the id it is given, and answers its name, its handle and that id.
	made := func(t *testing.T) (string, string, string) {
		t.Helper()

		name, image := realBuilderClone(t, cfg.CachePool)

		must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")

		var info struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(must("--format", "json", "info", image)), &info); err != nil || info.ID == "" {
			t.Fatalf("read %s's id: %v", image, err)
		}

		t.Cleanup(func() { realRemoveByID(t, bin, cfg, info.ID, name, c.trashClaimName(info.ID, name)) })

		return name, image, info.ID
	}

	t.Run("a generation alone", func(t *testing.T) {
		name, image, id := made(t)

		must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+gen)
		must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

		settled, err := c.settleCarriedGenerations(t.Context(), name, id)
		if err != nil || !settled {
			t.Fatalf("settleCarriedGenerations = %t, %v, want settled", settled, err)
		}

		// BACK IN THE TRASH UNDER ITS CLAIM'S NAME, CARRYING NOTHING, AND IN THE POOL UNDER NO NAME.
		claim := c.trashClaimName(id, name)

		// OR ALREADY GONE, deleted by the live node's purge as soon as it carried nothing.
		entries := realTrashEntries(t.Context(), t, bin, cfg)
		listed := slices.ContainsFunc(entries, func(e cacheTrashImage) bool { return e.ID == id })

		if listed && !slices.Contains(entries, cacheTrashImage{ID: id, Name: claim}) {
			t.Fatalf("the settled entry %s is in the trash, not under %s: %v", id, claim, entries)
		}

		if listed {
			// GONE SINCE THE LISTING, to the live node's purge, is gone too.
			out, err := realRBD(t.Context(), bin, cfg.User, "--format", "json", "snap", "ls", "--all", "-p",
				cfg.CachePool, "--image-id", id)

			var left []claimSnapshot

			switch {
			case err != nil && !slices.ContainsFunc(realTrashEntries(t.Context(), t, bin, cfg),
				func(e cacheTrashImage) bool { return e.ID == id }):
			case err != nil:
				t.Fatalf("list the settled entry's snapshots: %v", err)
			case json.Unmarshal(out, &left) != nil || len(left) != 0:
				t.Fatalf("the settled entry carries %+v, want nothing", left)
			}
		}

		pool := must("--format", "json", "ls", cfg.CachePool)
		if strings.Contains(pool, `"`+name+`"`) || strings.Contains(pool, claim) {
			t.Fatal("the settled entry is still in the pool")
		}

		// DELETED BY ITS ID, by this test or, first, by the live node's purge: gone either way, on
		// the trash's listing.
		_, rmErr := realRBD(t.Context(), bin, cfg.User, "trash", "rm", cfg.CachePool+"/"+id)
		if slices.ContainsFunc(realTrashEntries(t.Context(), t, bin, cfg), func(e cacheTrashImage) bool {
			return e.ID == id
		}) {
			t.Fatalf("the settled entry %s is still in the trash after its trash rm (%v)", id, rmErr)
		}
	})

	t.Run("a generation a child reads", func(t *testing.T) {
		name, image, id := made(t)

		suffix := make([]byte, 16)
		if _, err := rand.Read(suffix); err != nil {
			t.Fatal(err)
		}

		childName := "claimtest-" + hex.EncodeToString(suffix)
		child := cfg.CachePool + "/" + childName

		must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+gen)
		must("clone", "--rbd-default-clone-format", "2", image+"@"+gen, child)

		var childInfo struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(must("--format", "json", "info", child)), &childInfo); err != nil ||
			childInfo.ID == "" {
			t.Fatalf("read the child %s's id: %v", child, err)
		}

		// THE CHILD GOES BEFORE ITS PARENT, by its own id: this runs ahead of the parent's cleanup.
		t.Cleanup(func() { realRemoveByID(t, bin, cfg, childInfo.ID, childName) })

		must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

		settled, err := c.settleCarriedGenerations(t.Context(), name, id)
		if !errors.Is(err, errNotACapture) || !strings.Contains(err.Error(), "children") || settled {
			t.Fatalf("settleCarriedGenerations of a generation a child reads = %t, %v, want refused for it", settled,
				err)
		}

		// RETURNED UNTOUCHED: in the trash under its claim's name, its generation still the user
		// namespace's.
		if entries := realTrashEntries(t.Context(), t, bin, cfg); !slices.Contains(entries,
			cacheTrashImage{ID: id, Name: c.trashClaimName(id, name)}) {
			t.Fatalf("the entry %s is not back in the trash under its claim's name: %v", id, entries)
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

// realTrashEntries lists the cache pool's trash, read whole.
func realTrashEntries(ctx context.Context, t *testing.T, bin string, cfg config.CephConfig) []cacheTrashImage {
	t.Helper()

	out, err := realRBD(ctx, bin, cfg.User, "--format", "json", "trash", "ls", cfg.CachePool)
	if err != nil {
		t.Fatalf("list the trash: %v", err)
	}

	var entries []cacheTrashImage
	if err := json.Unmarshal(out, &entries); err != nil || entries == nil {
		t.Fatalf("read the trash: %v", err)
	}

	return entries
}

// realRemoveByID removes this test's image, the one with the given id, wherever it is: restored
// by that id if the trash holds it under one of the names given, then removed by a name only
// while that name is still the image of that id. Nothing else is touched.
func realRemoveByID(t *testing.T, bin string, cfg config.CephConfig, id string, names ...string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	defer cancel()

	rbd := func(args ...string) ([]byte, error) { return realRBD(ctx, bin, cfg.User, args...) }

	for _, e := range realTrashEntries(ctx, t, bin, cfg) {
		if e.ID == id && slices.Contains(names, e.Name) {
			if out, err := rbd("trash", "restore", "-p", cfg.CachePool, "--image-id", id); err != nil {
				t.Errorf("cleanup: restore %s: %v: %s", id, err, out)
			}
		}
	}

	for _, name := range names {
		image := cfg.CachePool + "/" + name

		// ONLY THE IMAGE OF THIS ID, under whichever name it has.
		out, err := rbd("--format", "json", "info", image)
		if err != nil {
			if !strings.Contains(err.Error(), "No such file") {
				t.Errorf("cleanup: read %s: %v", image, err)
			}

			continue
		}

		var info struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(out, &info) != nil || info.ID == "" {
			t.Errorf("cleanup: %s did not say which image it is", image)

			continue
		}

		if info.ID != id {
			continue
		}

		for _, args := range [][]string{{"snap", "purge", image}, {"rm", image}} {
			if _, err := rbd(append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)...); err != nil {
				t.Errorf("cleanup: rbd %v: %v", args, err)
			}
		}
	}

	if slices.ContainsFunc(realTrashEntries(ctx, t, bin, cfg), func(e cacheTrashImage) bool { return e.ID == id }) {
		t.Errorf("cleanup: the trash still holds %s", id)
	}

	if out, err := rbd("--format", "json", "ls", cfg.CachePool); err != nil {
		t.Errorf("cleanup: list the pool: %v", err)
	} else {
		var pool []string
		if json.Unmarshal(out, &pool) != nil {
			t.Error("cleanup: read the pool's listing")
		}

		for _, name := range names {
			if slices.Contains(pool, name) {
				t.Errorf("cleanup: the pool still holds %s", name)
			}
		}
	}
}
