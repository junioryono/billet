package ceph

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// testBuilderClone is the root disk clone of the builder whose golden these tests publish.
const testBuilderClone = "billet-" + testBuilder

// THE CALLER NAMES THE GENERATION, AND THE PUBLICATION TAKES IT AS NAMED (#1267): the
// provider records the name before it asks, so a snapshot whose `snap create` lost its
// answer is one its builder's teardown can name. A name outside the store's grammar, to
// the second, is refused before anything runs, and so is a source that is not one
// builder's clone, published under that builder's golden and labelled with that builder.
func TestAPublicationTakesTheGenerationItsCallerNamed(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	c := cloneClient(t, f)

	generation := c.NameGeneration(testPublishedAt)
	if generation != testCaptureGeneration {
		t.Fatalf("NameGeneration = %q, want %q", generation, testCaptureGeneration)
	}

	ref, err := c.PublishRoot(t.Context(), testBuilderClone, testGolden, generation, testGoldenMeta())
	if err != nil {
		t.Fatalf("PublishRoot: %v", err)
	}

	if ref != testGolden+"@"+generation {
		t.Errorf("PublishRoot answered %q, want the golden at %s", ref, generation)
	}

	f.ran(t, "snap", "create", "billet-cache/"+testBuilderClone+"@"+generation)

	otherBuilder := strings.Repeat("e", 32)
	otherMeta := testGoldenMeta()
	otherMeta["builder"] = otherBuilder

	for _, bad := range []struct {
		name, golden, generation string
		meta                     map[string]string
	}{
		{testBuilderClone, testGolden, "", testGoldenMeta()},
		{testBuilderClone, testGolden, "g2026", testGoldenMeta()},
		{testBuilderClone, testGolden, "gnot-a-time", testGoldenMeta()},
		{testBuilderClone, testGolden, "c20261021030405", testGoldenMeta()},
		{testBuilderClone, testGolden, "g20261021030405 ", testGoldenMeta()},
		{testBuilderClone, testGolden, "g20261021030405.5", testGoldenMeta()},
		{testBuilderClone, testGolden, "g20261021030405@x", testGoldenMeta()},
		{"billet-abc", testGolden, testCaptureGeneration, testGoldenMeta()},
		{testGolden, testGolden, testCaptureGeneration, testGoldenMeta()},
		{testBuilderClone, GoldenPrefix + otherBuilder, testCaptureGeneration, testGoldenMeta()},
		{testBuilderClone, testGolden, testCaptureGeneration, otherMeta},
	} {
		f := newCloneFake()

		if _, err := cloneClient(t, f).PublishRoot(t.Context(), bad.name, bad.golden, bad.generation,
			bad.meta); err == nil {
			t.Errorf("PublishRoot(%q, %q, %q, builder %q) was not refused", bad.name, bad.golden, bad.generation,
				bad.meta["builder"])
		}

		if len(f.calls) != 0 {
			t.Errorf("PublishRoot(%q, %q, %q) ran %v before refusing it", bad.name, bad.golden, bad.generation,
				f.calls)
		}
	}
}

// A GENERATION THAT WAS ALREADY THERE IS NOT A CREATE'S TO UNDO (#1267): it is another
// attempt's, named in its own record, and the undo of this one must not remove it.
func TestAPublicationLeavesAGenerationThatWasAlreadyThere(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	f.failOn, f.failErr = "snap", errors.New("rbd: failed to create snapshot: (17) File exists")

	if _, err := publishTestGolden(t.Context(), cloneClient(t, f)); err == nil {
		t.Fatal("PublishRoot succeeded over a generation that was already there")
	}

	if n := countCalls(f, "snap", "rm"); n != 0 {
		t.Errorf("the publication removed a generation it did not create (%d removals)", n)
	}
}

// A CAPTURE'S GENERATION IS REMOVED FROM ITS BUILDER'S CLONE BY ITS EXACT NAME (#1267),
// keeping the kernel client, and only a builder's clone is ever asked.
func TestACapturesGenerationIsRemovedByItsExactName(t *testing.T) {
	t.Parallel()

	f := newCloneFake()

	if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone, testCaptureGeneration); err != nil {
		t.Fatalf("RemoveRootGeneration: %v", err)
	}

	call := f.ran(t, "snap", "rm", "billet-cache/"+testBuilderClone+"@"+testCaptureGeneration)
	if !strings.Contains(strings.Join(call, " "), "--rbd_blocklist_on_break_lock false") {
		t.Errorf("the removal may blocklist the host's kernel client: %v", call)
	}

	for _, refused := range []struct{ name, generation string }{
		{testGolden, testCaptureGeneration}, {"billet-abc", testCaptureGeneration}, {testBuilderClone, "gnot"},
		{testBuilderClone, ""}, {testBuilderClone, "g20261021030405.5"},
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

// A REMOVAL THAT SAYS "NOT THERE" IS BELIEVED ONLY ON A LISTING'S PROOF (#1267): rbd answers
// ENOENT for a keyring it cannot find and an image it lists and cannot open, too, and the
// teardown lets the builder's jail go on this answer.
func TestAGenerationIsGoneOnlyOnAListingsProof(t *testing.T) {
	t.Parallel()

	enoent := errors.New("rbd: failed to remove snapshot: (2) No such file or directory")
	keyring := errors.New("auth: unable to find a keyring on /etc/ceph/ceph.client.x.keyring: (2) No such " +
		"file or directory")
	notOpen := errors.New("rbd: error opening image " + testBuilderClone + ": (2) No such file or directory")
	listed := fmt.Sprintf(`[{"id":3,"name":%q}]`, testCaptureGeneration)

	for _, c := range []struct {
		name    string
		stage   func(f *cloneFake)
		removed bool
	}{
		{"the clone's listing leaves it out", func(f *cloneFake) {
			f.snapList = `[{"id":1,"name":"g20261020000000"}]`
		}, true},
		{"the clone's listing still holds it", func(f *cloneFake) { f.snapList = listed }, false},
		{"the clone does not open and the pool leaves it out", func(f *cloneFake) {
			f.snapListErr, f.poolList = notOpen, `["golden-x"]`
		}, true},
		{"the clone does not open and the pool lists it", func(f *cloneFake) {
			f.snapListErr, f.poolList = notOpen, `["`+testBuilderClone+`"]`
		}, false},
		{"nothing can be listed", func(f *cloneFake) {
			f.snapListErr, f.poolListErr = keyring, keyring
		}, false},
		{"the clone's listing is not one", func(f *cloneFake) { f.snapList = "null" }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newCloneFake()
			f.failOn, f.failErr = "snap", enoent
			c.stage(f)

			err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone, testCaptureGeneration)
			if c.removed != (err == nil) {
				t.Fatalf("RemoveRootGeneration = %v, want gone %t", err, c.removed)
			}
		})
	}

	f := newCloneFake()
	f.failOn, f.failErr = "snap", errors.New("rbd: (110) Connection timed out")

	if err := cloneClient(t, f).RemoveRootGeneration(t.Context(), testBuilderClone,
		testCaptureGeneration); err == nil {
		t.Error("RemoveRootGeneration took a timed-out removal for done")
	}
}
