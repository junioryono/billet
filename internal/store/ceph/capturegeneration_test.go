package ceph

import (
	"errors"
	"strings"
	"testing"
)

// testBuilderClone is the root disk clone of the builder whose golden these tests publish.
const testBuilderClone = "billet-" + testBuilder

// THE CALLER NAMES THE GENERATION, AND THE PUBLICATION TAKES IT AS NAMED (#1267): the
// provider records the name before it asks, so a snapshot whose `snap create` lost its
// answer is one its builder's teardown can name. A name outside the store's grammar is
// refused before anything runs.
func TestAPublicationTakesTheGenerationItsCallerNamed(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	c := cloneClient(t, f)

	generation := c.NameGeneration(testPublishedAt)
	if generation != testCaptureGeneration {
		t.Fatalf("NameGeneration = %q, want %q", generation, testCaptureGeneration)
	}

	if _, ok := ParseGeneration(generation); !ok {
		t.Fatalf("NameGeneration answered %q, which is not a generation's name", generation)
	}

	ref, err := c.PublishRoot(t.Context(), "billet-abc", testGolden, generation, testGoldenMeta())
	if err != nil {
		t.Fatalf("PublishRoot: %v", err)
	}

	if ref != testGolden+"@"+generation {
		t.Errorf("PublishRoot answered %q, want the golden at %s", ref, generation)
	}

	f.ran(t, "snap", "create", "billet-cache/billet-abc@"+generation)

	for _, bad := range []string{
		"", "g", "g2026", "gnot-a-time", "c20261021030405", "g20261021030405 ", "-g1", "g20261021030405@x",
	} {
		f := newCloneFake()

		if _, err := cloneClient(t, f).PublishRoot(t.Context(), "billet-abc", testGolden, bad,
			testGoldenMeta()); err == nil {
			t.Errorf("PublishRoot accepted the generation %q", bad)
		}

		if len(f.calls) != 0 {
			t.Errorf("PublishRoot of the generation %q ran %v before refusing it", bad, f.calls)
		}
	}
}

// A CAPTURE'S GENERATION IS REMOVED FROM ITS BUILDER'S CLONE BY ITS EXACT NAME (#1267),
// keeping the kernel client, and an absent clone or snapshot is nothing left to remove;
// any other failure is said, never taken for done.
func TestACapturesGenerationIsRemovedByItsExactName(t *testing.T) {
	t.Parallel()

	f := newCloneFake()

	if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone, testCaptureGeneration); err != nil {
		t.Fatalf("RemoveRootGeneration: %v", err)
	}

	call := f.ran(t, "snap", "rm", "billet-cache/"+testBuilderClone+"@"+testCaptureGeneration)
	if call == nil {
		t.Fatalf("the generation was not removed by its name; rbd ran %v", f.calls)
	}

	if !strings.Contains(strings.Join(call, " "), "--rbd_blocklist_on_break_lock false") {
		t.Errorf("the removal may blocklist the host's kernel client: %v", call)
	}

	for _, absent := range []string{
		"rbd: error opening image billet-abc: (2) No such file or directory",
		"rbd: failed to remove snapshot: (2) No such file or directory",
	} {
		f := newCloneFake()
		f.failOn, f.failErr = "snap", errors.New(absent)

		if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone,
			testCaptureGeneration); err != nil {
			t.Errorf("RemoveRootGeneration when rbd said %q = %v, want nothing left to remove", absent, err)
		}
	}

	f = newCloneFake()
	f.failOn, f.failErr = "snap", errors.New("rbd: (110) Connection timed out")

	if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone,
		testCaptureGeneration); err == nil {
		t.Error("RemoveRootGeneration took a timed-out removal for done")
	}

	for _, refused := range []struct{ name, generation string }{
		{testGolden, testCaptureGeneration}, {"billet-abc", testCaptureGeneration}, {testBuilderClone, "gnot"},
		{testBuilderClone, ""},
	} {
		f := newCloneFake()

		if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), refused.name,
			refused.generation); err == nil {
			t.Errorf("RemoveRootGeneration(%q, %q) was not refused", refused.name, refused.generation)
		}

		if len(f.calls) != 0 {
			t.Errorf("RemoveRootGeneration(%q, %q) ran %v", refused.name, refused.generation, f.calls)
		}
	}
}
