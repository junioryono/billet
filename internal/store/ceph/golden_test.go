package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// testBuilder is the lease whose golden these tests publish, and testGolden its disk.
const (
	testBuilder = "4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"
	testGolden  = GoldenPrefix + testBuilder
)

// testGoldenMeta is what a publication records about who published the golden.
func testGoldenMeta() map[string]string {
	return map[string]string{
		"deployment": "dep-1", "node": "dep-1/ubuntu-01", "snapshot": "gold-1",
		"scope": "repository:acme/app", "builder": testBuilder,
	}
}

var testPublishedAt = time.Date(2026, 10, 21, 3, 4, 5, 0, time.UTC)

// testCaptureGeneration is the generation a capture at testPublishedAt names.
const testCaptureGeneration = "g20261021030405"

// publishTestGolden publishes the clone billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0 as testGolden, labelled with
// testGoldenMeta, under the generation a capture at testPublishedAt names, as the
// provider names it.
func publishTestGolden(ctx context.Context, c *Client) (string, error) {
	return c.PublishRoot(ctx, "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0", testGolden, c.NameGeneration(testPublishedAt), testGoldenMeta())
}

// A ROOT DISK IS PUBLISHED IN PLACE: snapshotted as a generation, renamed to the
// golden's name, then labelled with who published it, all in the cache pool and all
// keeping the kernel client the paused guest's device still belongs to. Asserted on
// the positional specs and their order, because the snapshot taken after the rename
// would name a clone that no longer exists, one taken on the golden's name would be
// of nothing, and a label written before the rename would stay on the builder's
// clone.
func TestARootDiskIsPublishedAsAGoldenInPlace(t *testing.T) {
	t.Parallel()

	f := newCloneFake()

	ref, err := publishTestGolden(t.Context(), cloneClient(t, f))
	if err != nil {
		t.Fatalf("PublishRoot: %v", err)
	}

	if ref != testGolden+"@g20261021030405" {
		t.Errorf("PublishRoot answered %q, want the golden at the generation it made", ref)
	}

	snapshot, rename := callIndex(f, "snap create"), callIndex(f, "rename")
	if snapshot < 0 || rename < 0 || snapshot > rename {
		t.Fatalf("want the snapshot and then the rename; billet ran %v", f.calls)
	}

	if got := f.calls[snapshot]; got[len(got)-1] != "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405" {
		t.Errorf("the generation was taken as %q", got[len(got)-1])
	}

	if got := f.calls[rename]; !slices.Equal(got[len(got)-2:],
		[]string{"billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0", "billet-cache/" + testGolden}) {
		t.Errorf("the rename was %v", got[len(got)-2:])
	}

	// THE LABEL, every key in its fixed order, on the golden's name, after the rename.
	var labels [][]string

	for i, call := range f.calls {
		if words := dropFlags(call); len(words) >= 3 && words[0] == "image-meta" && words[1] == "set" &&
			!strings.HasSuffix(words[2], "/"+GenerationLockName) {
			if i < rename {
				t.Errorf("a label was written before the rename: %v", call)
			}

			labels = append(labels, words[2:])
		}
	}

	want := [][]string{
		{"billet-cache/" + testGolden, "billet.golden.deployment", "dep-1"},
		{"billet-cache/" + testGolden, "billet.golden.node", "dep-1/ubuntu-01"},
		{"billet-cache/" + testGolden, "billet.golden.snapshot", "gold-1"},
		{"billet-cache/" + testGolden, "billet.golden.scope", "repository:acme/app"},
		{"billet-cache/" + testGolden, "billet.golden.builder", testBuilder},
	}
	if !slices.EqualFunc(labels, want, slices.Equal) {
		t.Errorf("the labels were %v, want %v", labels, want)
	}

	// THE KERNEL CLIENT IS KEPT (#394): every one changes an image the paused guest's
	// device still has mapped, but the reads of the name's retirement before them.
	for _, call := range f.calls {
		if sub := subcommandOf(call); !slices.Contains(call, "list") && !slices.Contains(call, "get") &&
			sub != "ls" && sub != "info" && sub != "lock" && sub != "create" && !slices.Contains(call, "ls") &&
			!slices.Contains(call, "remove") && !slices.Contains(call, "billet-images/"+GenerationLockName) &&
			!strings.Contains(strings.Join(call, " "), "--rbd_blocklist_on_break_lock false") {
			t.Errorf("%v may blocklist the kernel client that maps the clone", call)
		}
	}
}

// A RENAME THAT FAILS LEAVES THE CLONE AS IT WAS, whether or not the cluster renamed
// it: a rename cut short can have taken effect, so it is renamed back from the
// golden's name (an absence there meaning it never moved) and the generation it took
// is removed, so the builder's discard moves a clone with no snapshot to the trash,
// which the purge can delete. AND ON A CONTEXT OF ITS OWN: the caller's is cancelled
// by the failing command itself, as a deadline would, and the undo still runs.
func TestAPublicationWhoseRenameFailsIsUndoneWhicheverWayItWent(t *testing.T) {
	t.Parallel()

	notThere := errors.New("rbd: error opening image " + testGolden + ": (2) No such file or directory")

	for _, tc := range []struct {
		name string
		// back is what the rename back answers: absent if the rename never
		// happened, success if it did.
		back error
	}{
		{"the rename never happened", notThere},
		{"the rename happened and still failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			f := newCloneFake()
			f.failOn = "rename"
			f.failSeq = []error{errors.New("rbd: context deadline exceeded"), tc.back}
			f.onFail = cancel

			_, err := publishTestGolden(ctx, cloneClient(t, f))
			if err == nil || !strings.Contains(err.Error(), "rename billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0") {
				t.Fatalf("PublishRoot = %v, want the rename's failure", err)
			}

			if strings.Contains(err.Error(), "could not be undone") {
				t.Errorf("an undone rename was reported as not undone: %v", err)
			}

			if ctx.Err() == nil {
				t.Fatal("the caller's context was not cancelled by the failure, so nothing here proves the " +
					"undo has a context of its own")
			}

			var renames [][]string
			for _, call := range f.calls {
				if subcommandOf(call) == "rename" {
					renames = append(renames, call[len(call)-2:])
				}
			}

			if len(renames) != 2 || !slices.Equal(renames[1], []string{"billet-cache/" + testGolden, "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"}) {
				t.Errorf("the renames were %v, want the publication's and then one back", renames)
			}

			removal := f.ran(t, "snap", "rm")
			if got := removal[len(removal)-1]; got != "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405" {
				t.Errorf("the failed publication removed %q, not the generation it took", got)
			}
		})
	}
}

// A SNAPSHOT THAT FAILED MAY STILL HAVE BEEN MADE, so it is removed, on a context of
// its own, and the publication goes no further.
func TestAPublicationWhoseSnapshotFailsRemovesWhatItMayHaveMade(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f := newCloneFake()
	f.failOn = "snap"
	f.failSeq = []error{errors.New("rbd: context deadline exceeded")}
	f.onFail = cancel

	if _, err := publishTestGolden(ctx, cloneClient(t, f)); err == nil {
		t.Fatal("PublishRoot reported success after its snapshot failed")
	}

	if ctx.Err() == nil {
		t.Fatal("the caller's context was not cancelled by the failure")
	}

	f.ran(t, "snap", "rm", "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405")

	if callIndex(f, "rename") >= 0 {
		t.Errorf("a publication whose snapshot failed went on to rename: %v", f.calls)
	}
}

// A LABEL THAT CANNOT BE WRITTEN WITHDRAWS THE PUBLICATION: a golden whose metadata
// does not say who published it could never be reclaimed by anyone.
func TestAPublicationWhoseLabelFailsIsWithdrawn(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	f.failOn = "image-meta"
	f.failSeq = []error{errors.New("rbd: (110) Connection timed out")}

	_, err := publishTestGolden(t.Context(), cloneClient(t, f))
	if err == nil || !strings.Contains(err.Error(), "record who published") {
		t.Fatalf("PublishRoot = %v, want the label's failure", err)
	}

	var renames [][]string
	for _, call := range f.calls {
		if subcommandOf(call) == "rename" {
			renames = append(renames, call[len(call)-2:])
		}
	}

	if len(renames) != 2 || !slices.Equal(renames[1], []string{"billet-cache/" + testGolden, "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"}) {
		t.Errorf("the renames were %v, want the publication's and then one back", renames)
	}

	f.ran(t, "snap", "rm", "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405")
}

// AN UNDO THAT FAILS IS TRIED AGAIN, and only one that fails every time is reported,
// saying what it may have left behind.
func TestAFailedUndoIsTriedAgainBeforeItIsReported(t *testing.T) {
	t.Parallel()

	failed := errors.New("rbd: (110) Connection timed out")

	t.Run("the snapshot's removal succeeds on its third try", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "snap"
		f.failSeq = []error{errors.New("rbd: context deadline exceeded"), failed, failed, nil}

		_, err := publishTestGolden(t.Context(), cloneClient(t, f, noUndoBackoff))
		if err == nil || strings.Contains(err.Error(), "could not be removed") {
			t.Fatalf("PublishRoot = %v, want the snapshot's failure and an undo that succeeded", err)
		}

		if n := countCalls(f, "snap", "rm"); n != 3 {
			t.Errorf("the snapshot's removal was asked %d times, want 3", n)
		}
	})

	t.Run("the snapshot's removal fails every time", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "snap"
		f.failSeq = []error{errors.New("rbd: context deadline exceeded"), failed, failed, failed}

		_, err := publishTestGolden(t.Context(), cloneClient(t, f, noUndoBackoff))
		if err == nil || !strings.Contains(err.Error(), "could not be removed") ||
			!strings.Contains(err.Error(), "after 3 attempts") {
			t.Fatalf("PublishRoot = %v, want the undo reported after three attempts", err)
		}
	})

	t.Run("the rename back fails every time", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "rename"
		f.failSeq = []error{errors.New("rbd: context deadline exceeded"), failed, failed, failed}

		_, err := publishTestGolden(t.Context(), cloneClient(t, f, noUndoBackoff))
		if err == nil || !strings.Contains(err.Error(), "could not be undone") ||
			!strings.Contains(err.Error(), "may hold the builder's disk") {
			t.Fatalf("PublishRoot = %v, want the withdrawal reported as not undone", err)
		}

		if n := countCalls(f, "rename"); n != 4 {
			t.Errorf("rename was asked %d times, want the publication's and three back", n)
		}
	})
}

// A NAME THAT IS NOT A GOLDEN'S IS REFUSED BEFORE ANYTHING RUNS: the trash purge
// deletes `billet-*` disks and `cache-*` volumes, so a golden under either name would
// be deleted under every restore of it, and one under any name but GoldenPrefix and a
// lease id could never be listed or reclaimed.
func TestAGoldenNameThatASweepWouldTakeIsRefused(t *testing.T) {
	t.Parallel()

	for _, golden := range []string{
		"billet-app", "cache-v-app", "app", "golden-", "golden-app", "golden-a/b", "-golden-a",
		testGolden + "-state", testGolden + "-memory", GoldenPrefix + strings.ToUpper(testBuilder),
	} {
		f := newCloneFake()

		if _, err := cloneClient(t, f).PublishRoot(t.Context(), "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0", golden, testCaptureGeneration, testGoldenMeta()); err == nil {
			t.Errorf("PublishRoot accepted the golden name %q", golden)
		}

		if len(f.calls) != 0 {
			t.Errorf("a refused name %q still ran %v", golden, f.calls)
		}
	}
}

// A LABEL rbd COULD NOT CARRY AS IT IS, OR ONE A RECLAIM COULD NOT BE SCOPED BY, IS
// REFUSED BEFORE ANYTHING RUNS.
func TestAGoldenLabelItCouldNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(map[string]string){
		"an unknown key":           func(m map[string]string) { m["owner"] = "x" },
		"no deployment":            func(m map[string]string) { delete(m, "deployment") },
		"no builder":               func(m map[string]string) { m["builder"] = "" },
		"a value beginning with -": func(m map[string]string) { m["snapshot"] = "-x" },
		"a value beginning with a space": func(m map[string]string) {
			m["scope"] = " repository:acme/app"
		},
		"a newline":    func(m map[string]string) { m["node"] = "dep-1/\nubuntu-01" },
		"a long value": func(m map[string]string) { m["scope"] = strings.Repeat("s", 257) },
	} {
		meta := testGoldenMeta()
		edit(meta)

		f := newCloneFake()

		if _, err := cloneClient(t, f).PublishRoot(t.Context(), "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0", testGolden, testCaptureGeneration, meta); err == nil {
			t.Errorf("PublishRoot accepted %s", name)
		}

		if len(f.calls) != 0 {
			t.Errorf("a refused label (%s) still ran %v", name, f.calls)
		}
	}
}

// A WITHDRAWAL PUTS THE CLONE BACK UNDER ITS NAME AND REMOVES THE GENERATION, a
// rename already undone (a retry) still removes the generation, and each of its two
// steps that fails every time is reported.
func TestAWithdrawnGoldenIsTheBuildersCloneAgain(t *testing.T) {
	t.Parallel()

	ref := testGolden + "@g20261021030405"

	t.Run("published", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()

		if err := cloneClient(t, f).WithdrawRoot(t.Context(), ref, "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"); err != nil {
			t.Fatalf("WithdrawRoot: %v", err)
		}

		rename, removal := callIndex(f, "rename"), callIndex(f, "snap rm")
		if rename < 0 || removal < 0 || rename > removal {
			t.Fatalf("want the rename back and then the snapshot's removal; billet ran %v", f.calls)
		}

		if got := f.calls[rename]; !slices.Equal(got[len(got)-2:],
			[]string{"billet-cache/" + testGolden, "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"}) {
			t.Errorf("the rename back was %v", got[len(got)-2:])
		}

		if got := f.calls[removal]; got[len(got)-1] != "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405" {
			t.Errorf("the withdrawal removed %q", got[len(got)-1])
		}
	})

	t.Run("already renamed back", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "rename"
		f.failErr = errors.New("rbd: error opening image " + testGolden + ": (2) No such file or directory")

		if err := cloneClient(t, f).WithdrawRoot(t.Context(), ref, "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"); err != nil {
			t.Fatalf("WithdrawRoot after the rename was undone: %v", err)
		}

		f.ran(t, "snap", "rm", "billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405")
	})

	t.Run("the rename back is refused", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "rename"
		f.failErr = errors.New("rbd: (16) Device or resource busy")

		err := cloneClient(t, f, noUndoBackoff).WithdrawRoot(t.Context(), ref, "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0")
		if err == nil || !strings.Contains(err.Error(), "back to billet-cache/billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0") {
			t.Fatalf("WithdrawRoot = %v, want the refused rename reported", err)
		}

		if callIndex(f, "snap rm") >= 0 {
			t.Errorf("a withdrawal whose rename back failed removed the generation the golden still holds: %v",
				f.calls)
		}
	})

	t.Run("the generation cannot be removed", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "snap"
		f.failErr = errors.New("rbd: (16) Device or resource busy")

		err := cloneClient(t, f, noUndoBackoff).WithdrawRoot(t.Context(), ref, "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0")
		if err == nil || !strings.Contains(err.Error(), "remove the snapshot") {
			t.Fatalf("WithdrawRoot = %v, want the generation's removal reported", err)
		}
	})
}

// A RESTORE'S DISK IS A CLONE OF THE GOLDEN'S GENERATION, from the cache pool, and
// only of one: an image-pool reference, a golden's unnamed head or a snapshot billet
// did not publish is refused before rbd is asked.
func TestARestoresDiskIsAGoldensGeneration(t *testing.T) {
	t.Parallel()

	f := newCloneFake()

	device, err := cloneClient(t, f).CloneGolden(t.Context(), testGolden+"@g20261021030405", "billet-fork")
	if err != nil {
		t.Fatalf("CloneGolden: %v", err)
	}

	if device != "/dev/rbd0" {
		t.Errorf("CloneGolden returned %q, not the device rbd printed", device)
	}

	clone := f.ran(t, "clone")
	if !slices.Equal(clone[len(clone)-2:],
		[]string{"billet-cache/" + testGolden + "@g20261021030405", "billet-cache/billet-fork"}) {
		t.Errorf("the clone was %v", clone[len(clone)-2:])
	}

	for _, ref := range []string{"ubuntu-2404-x64@g20261021030405", testGolden, testGolden + "@cap",
		testGolden + "@g1", "billet-4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0@g20261021030405", "golden-app@g20261021030405"} {
		refused := newCloneFake()

		if _, err := cloneClient(t, refused).CloneGolden(t.Context(), ref, "billet-fork"); err == nil {
			t.Errorf("CloneGolden accepted %q", ref)
		}

		if len(refused.calls) != 0 {
			t.Errorf("a refused reference %q still ran %v", ref, refused.calls)
		}
	}
}

// A GOLDEN THAT IS GONE IS DISTINGUISHABLE, as a missing image-pool generation is,
// and a clone whose map fails is removed rather than left with no jail naming it.
func TestAGoldenCloneThatCannotCompleteIsReported(t *testing.T) {
	t.Parallel()

	t.Run("gone", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "clone"
		f.failErr = errors.New("rbd: error opening image " + testGolden + ": (2) No such file or directory")

		_, err := cloneClient(t, f).CloneGolden(t.Context(), testGolden+"@g20261021030405", "billet-fork")
		if !errors.Is(err, ErrNoSuchGolden) {
			t.Errorf("CloneGolden of a missing golden = %v, want ErrNoSuchGolden", err)
		}
	})

	t.Run("unmappable", func(t *testing.T) {
		t.Parallel()

		f := newCloneFake()
		f.failOn = "device map"

		if _, err := cloneClient(t, f).CloneGolden(t.Context(), testGolden+"@g20261021030405",
			"billet-fork"); err == nil {
			t.Fatal("CloneGolden reported success for a clone it could not map")
		}

		f.ran(t, "trash", "mv", "billet-cache/billet-fork")
	})
}

// The value firecracker's goldenDiskPrefix holds, which that package asserts too:
// it may not import the store, and a drift would publish a golden under a name this
// package's sweeps do not keep.
func TestTheGoldenPrefixIsTheOneTheProviderPublishes(t *testing.T) {
	t.Parallel()

	if GoldenPrefix != "golden-" {
		t.Errorf("GoldenPrefix is %q, and the Firecracker provider publishes goldens as golden-*", GoldenPrefix)
	}
}

// noUndoBackoff makes an undo try again at once.
func noUndoBackoff(c *Client) { c.undoBackoff = 0 }

// callIndex is the position of the first invocation of sub, or -1.
func callIndex(f *cloneFake, sub string) int {
	for i, call := range f.calls {
		if subcommandOf(call) == sub || strings.HasPrefix(strings.Join(dropFlags(call), " "), sub) {
			return i
		}
	}

	return -1
}

// countCalls counts the invocations whose words begin with words.
func countCalls(f *cloneFake, words ...string) int {
	n := 0

	for _, call := range f.calls {
		if got := dropFlags(call); len(got) >= len(words) && slices.Equal(got[:len(words)], words) {
			n++
		}
	}

	return n
}

// dropFlags is an invocation's words without its flags and their values.
func dropFlags(args []string) []string {
	var words []string

	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			i++

			continue
		}

		words = append(words, args[i])
	}

	return words
}

// A RETIRED GOLDEN NAME IS NEVER PUBLISHED AGAIN: a reclaim retired it before moving
// its disk, and the purge may finish that move by name on any node, however late; nor
// is one whose retirement cannot be read. Nothing is snapshotted or renamed.
func TestARetiredGoldenNameIsNeverPublishedAgain(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		reclaimed      bool
		failOn         string
		said           string
		retired, works bool
	}{
		"its name was retired":          {reclaimed: true, retired: true, said: "never published again"},
		"its retirement cannot be read": {failOn: "image-meta get", said: "could not tell"},
		"its name was never retired":    {works: true},
	} {
		f := newCloneFake()
		f.reclaimed, f.failOn = tc.reclaimed, tc.failOn

		_, err := publishTestGolden(t.Context(), cloneClient(t, f))

		if tc.works {
			if err != nil {
				t.Errorf("PublishRoot when %s = %v, want it published", name, err)
			}

			if got := f.calls[1]; !slices.Contains(got, "billet-cache/"+goldenShareLockName) ||
				!slices.Contains(got, "billet.reclaimed."+testBuilder) {
				t.Errorf("PublishRoot asked %v second, want the share-lock image's retirement key", got)
			}

			continue
		}

		if err == nil || errors.Is(err, ErrGoldenRetired) != tc.retired || errors.Is(err, ErrGoldenOpen) ||
			!strings.Contains(err.Error(), tc.said) {
			t.Errorf("PublishRoot when %s = %v, want %q", name, err, tc.said)
		}

		if callIndex(f, "snap create") >= 0 || callIndex(f, "rename") >= 0 {
			t.Errorf("PublishRoot when %s went on to publish: %v", name, f.calls)
		}
	}
}

// A NAME IS RETIRED BY EITHER RECORD, AND FREE ONLY WHEN BOTH ARE READ: the lock
// image's key, missing only from an image that opens, and the trash, which keeps a
// reclaimed golden until the purge deletes it; a lock image an operator removed, or
// one recreated without its keys, still finds the golden in the trash. A lock image
// listed but unreadable, or any read that fails, refuses. Never the metadata as json.
func TestAGoldenNameIsRetiredByEitherRecord(t *testing.T) {
	t.Parallel()

	builder := testGolden[len(GoldenPrefix):]
	inTrash := `[{"id":"a","name":"` + testGolden + `"}]`

	for name, tc := range map[string]struct {
		keyFound, opens, listed bool
		trash                   string
		failLs                  bool
		retired, free           bool
		said                    string
	}{
		"the key on a lock image, an empty trash": {keyFound: true, opens: true, trash: `[]`, retired: true,
			said: "lease " + builder},
		"a recreated lock image without the key, the golden in the trash": {opens: true, listed: true,
			trash: inTrash, retired: true, said: "lease " + builder},
		"no lock image, the golden in the trash":       {trash: inTrash, retired: true, said: "lease " + builder},
		"a lock image without the key, an empty trash": {opens: true, listed: true, trash: `[]`, free: true},
		"no lock image, an empty trash":                {trash: `[]`, free: true},
		"a lock image listed but unreadable":           {listed: true, trash: `[]`, said: "cannot be opened"},
		"a pool listing that cannot be read":           {failLs: true, trash: `[]`, said: "could not tell"},
		"a trash that cannot be read":                  {opens: true, trash: `nope`, said: "could not tell"},
	} {
		enoent := errors.New("rbd: error opening image golden-share-lock: (2) No such file or directory")

		run := func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch {
			case slices.Contains(args, "image-meta") && slices.Contains(args, "list"):
				return nil, errors.New("the lock image's metadata was read whole")
			case slices.Contains(args, "image-meta"):
				if tc.keyFound {
					return []byte("d\n"), nil
				}

				return nil, enoent
			case slices.Contains(args, "info"):
				if tc.opens {
					return []byte(`{"size":1}`), nil
				}

				return nil, enoent
			case slices.Contains(args, "trash"):
				return []byte(tc.trash), nil
			case slices.Contains(args, "ls"):
				if tc.failLs {
					return nil, errors.New("rbd: (110) timed out")
				}

				if tc.listed {
					return []byte(`["` + goldenShareLockName + `"]`), nil
				}

				return []byte(`[]`), nil
			default:
				return nil, fmt.Errorf("unexpected rbd %v", args)
			}
		}

		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
		if err != nil {
			t.Fatal(err)
		}

		err = c.GoldenNameFree(t.Context(), testGolden)

		switch {
		case tc.free:
			if err != nil {
				t.Errorf("GoldenNameFree when %s = %v, want the name free", name, err)
			}
		case err == nil || errors.Is(err, ErrGoldenRetired) != tc.retired || !strings.Contains(err.Error(), tc.said):
			t.Errorf("GoldenNameFree when %s = %v, want retired %t and %q", name, err, tc.retired, tc.said)
		}
	}
}

// A RECLAIMED GOLDEN'S CLONES ARE READ FROM THE TRASH BY ITS ENTRY'S ID; a builder the
// trash holds no golden of has none; a trash or a listing that cannot be read is an
// error, never "none".
func TestAReclaimedGoldensClonesAreReadFromTheTrash(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		trash, children string
		failChildren    bool
		want            []string
		fails           bool
	}{
		"a reclaimed golden with a fork": {trash: `[{"id":"f6feeb562d90b4","name":"` + testGolden + `"}]`,
			children: `[{"pool":"billet-cache","pool_namespace":"","image":"billet-fork"}]`,
			want:     []string{"billet-cache/billet-fork"}},
		"no such golden in the trash": {trash: `[{"id":"x","name":"golden-other"}]`},
		"a trash that cannot be read": {trash: `nope`, fails: true},
		"clones that cannot be read": {trash: `[{"id":"f6feeb562d90b4","name":"` + testGolden + `"}]`,
			failChildren: true, fails: true},
	} {
		run := func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch {
			case slices.Contains(args, "trash"):
				return []byte(tc.trash), nil
			case slices.Contains(args, "children"):
				if tc.failChildren {
					return nil, errors.New("rbd: (110) timed out")
				}

				if !slices.Contains(args, "f6feeb562d90b4") {
					return nil, fmt.Errorf("children asked by %v, want the trash entry's id", args)
				}

				return []byte(tc.children), nil
			default:
				return nil, fmt.Errorf("unexpected rbd %v", args)
			}
		}

		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
		if err != nil {
			t.Fatal(err)
		}

		clones, err := c.TrashedGoldenClones(t.Context(), testBuilder)

		switch {
		case tc.fails:
			if err == nil {
				t.Errorf("TrashedGoldenClones when %s = %v, want an error", name, clones)
			}
		case err != nil || !slices.Equal(clones, tc.want):
			t.Errorf("TrashedGoldenClones when %s = %v, %v, want %v", name, clones, err, tc.want)
		}
	}
}

// A CLONE WHOSE GENERATION A REAP REMOVED IS NEVER PUBLISHED AS A GOLDEN: its kernel
// pairing went with it. The proof and the rename are made under the generation lock
// a reap holds, which is let go after.
func TestAClonOfAReapedGenerationIsNotPublished(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	f.reaped = true

	_, err := publishTestGolden(t.Context(), cloneClient(t, f))
	if err == nil || !strings.Contains(err.Error(), "was reaped") {
		t.Fatalf("PublishRoot of a clone whose generation was reaped = %v, want it refused", err)
	}

	if callIndex(f, "rename") >= 0 {
		t.Errorf("PublishRoot renamed a clone whose generation was reaped: %v", f.calls)
	}

	if f.lockCookie != "" {
		t.Error("the refused publication kept the generation lock")
	}

	live := newCloneFake()
	if _, err := publishTestGolden(t.Context(), cloneClient(t, live)); err != nil {
		t.Fatalf("PublishRoot: %v", err)
	}

	lock, proof, rename := callIndex(live, "lock"), callIndex(live, "snap ls"), callIndex(live, "rename")

	release := -1
	for i, call := range live.calls {
		if slices.Contains(call, "lock") && slices.Contains(call, "rm") {
			release = i
		}
	}

	if lock < 0 || proof < lock || rename < proof || release < rename || live.lockCookie != "" {
		t.Errorf("PublishRoot ran %v, want the generation lock, the proof, the rename, and only then the lock let go",
			live.calls)
	}

	if locked := live.calls[lock]; !slices.Contains(locked, "billet-images/"+GenerationLockName) {
		t.Errorf("PublishRoot locked %v, want the image pool's generation lock", locked)
	}

	// IT SAYS IT WAITS BEFORE IT ASKS, AND STOPS SAYING SO ONCE IT HOLDS THE LOCK.
	announce, withdraw := -1, -1
	for i, call := range live.calls {
		if slices.Contains(call, "billet.waiting") && slices.Contains(call, "set") && announce < 0 {
			announce = i
		}

		if slices.Contains(call, "billet.waiting") && slices.Contains(call, "remove") {
			withdraw = i
		}
	}

	if announce < 0 || announce > lock || withdraw < lock || withdraw > rename {
		t.Errorf("PublishRoot ran %v, want its waiting token set before the lock and removed once it holds it",
			live.calls)
	}
}

// A RELEASE OF THE GENERATION LOCK THAT FAILS AFTER A PUBLICATION SUCCEEDED FAILS
// NOTHING: the caller would otherwise hold a golden it was told was not published.
func TestAFailedReleaseAfterAPublicationIsNoFailure(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	f.lockLsFails = true

	ref, err := publishTestGolden(t.Context(), cloneClient(t, f, noUndoBackoff))
	if err != nil || ref == "" {
		t.Fatalf("PublishRoot whose lock release failed = %q, %v, want it published", ref, err)
	}

	// A RELEASE THAT FAILS ONCE IS TRIED AGAIN, and the lock is let go: one left behind
	// would hold every paused capture until the stale bound.
	once := newCloneFake()
	once.lockLsFailures = 1

	if _, err := publishTestGolden(t.Context(), cloneClient(t, once, noUndoBackoff)); err != nil {
		t.Fatalf("PublishRoot whose release failed once = %v", err)
	}

	if once.lockCookie != "" {
		t.Error("a release that failed once was not tried again, and the generation lock is still held")
	}
}

// A RETRIED RELEASE THAT FINDS ITS COOKIE GONE WAS RELEASED, its first attempt's
// removal committed and only the answer lost; only a first attempt finding it gone
// says the lock was broken.
func TestARetriedReleaseThatFindsItsCookieGoneWasReleased(t *testing.T) {
	t.Parallel()

	f := newCloneFake()
	c := cloneClient(t, f, noUndoBackoff)

	lock, err := c.takeGoldenLock(t.Context(), c.generationLock(), generationLockStaleAfter, generationLockRetry,
		generationLockRetry, nil)
	if err != nil {
		t.Fatal(err)
	}

	// THE FIRST ATTEMPT'S REMOVAL LANDS, ITS ANSWER LOST.
	f.lockRmCommitsThenFails = true

	if err := c.releaseGoldenLock(t.Context(), lock); err != nil {
		t.Errorf("a release whose first removal landed and lost its answer = %v, want released", err)
	}

	broken := newCloneFake()
	bc := cloneClient(t, broken, noUndoBackoff)

	stolen, err := bc.takeGoldenLock(t.Context(), bc.generationLock(), generationLockStaleAfter, generationLockRetry,
		generationLockRetry, nil)
	if err != nil {
		t.Fatal(err)
	}

	broken.lockCookie = "someone-else"

	if err := bc.releaseGoldenLock(t.Context(), stolen); !errors.Is(err, errLockNotHeld) {
		t.Errorf("a release whose lock was broken from under it = %v, want it said", err)
	}

	// NOR WHEN THE FIRST ATTEMPT'S LISTING FAILED BEFORE ANY REMOVAL WAS SENT: the
	// retry that finds another holder reports the lock broken.
	listing := newCloneFake()
	lc := cloneClient(t, listing, noUndoBackoff)

	held, err := lc.takeGoldenLock(t.Context(), lc.generationLock(), generationLockStaleAfter, generationLockRetry,
		generationLockRetry, nil)
	if err != nil {
		t.Fatal(err)
	}

	listing.lockCookie, listing.lockLsFailures = "someone-else", 1

	if err := lc.releaseGoldenLock(t.Context(), held); !errors.Is(err, errLockNotHeld) {
		t.Errorf("a release whose listing failed, then found another holder = %v, want the lock said broken", err)
	}
}
