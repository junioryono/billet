package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// fakeSnap is one snapshot as untrackedFake lists it.
type fakeSnap struct {
	name      string
	id, size  uint64
	protected bool
}

// snapLS is `rbd snap ls --format json` as the reference cluster answered it on
// 2026-12-05, written out by hand so no tag of billet's own types decides the bytes.
func snapLS(snaps []fakeSnap) string {
	parts := make([]string, 0, len(snaps))
	for _, s := range snaps {
		parts = append(parts, fmt.Sprintf(`{"id":%d,"name":%q,"size":%d,"protected":"%t",`+
			`"timestamp":"Fri Aug 14 01:04:53 2026","namespace":{"type":"user"}}`, s.id, s.name, s.size, s.protected))
	}

	return "[" + strings.Join(parts, ",") + "]"
}

// untrackedFake answers what an untracked reap asks of one image's snapshots, metadata
// and clones as rbd does, json only when asked for it and the trash's clones only with
// --all, and leaves the publish lock to the import fake beneath it.
type untrackedFake struct {
	base  *importFake
	snaps []fakeSnap
	// metadata is `image-meta list --format json`'s answer; children each snapshot's
	// clones outside the trash and trashed its clones in it, as rbd names them.
	metadata          string
	children, trashed map[string]string
	// snapsErr, metadataErr and childrenRaw fail or garble those answers.
	snapsErr, metadataErr error
	childrenRaw           string
	childrenErr           map[string]error
	calls                 [][]string
	// atReplan runs before the second listing, the one under the lock, and lockedAtReplan
	// says whether the publish lock was then held.
	atReplan       func()
	listings       int
	lockedAtReplan bool
}

func (f *untrackedFake) run(ctx context.Context, bin string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.calls = append(f.calls, slices.Clone(args))
	asJSON := slices.Contains(args, "--format") && slices.Contains(args, "json")

	switch {
	case slices.Contains(args, "snap") && slices.Contains(args, "ls"):
		f.listings++
		if f.listings == 2 {
			f.lockedAtReplan = f.base.lockTaken != ""
			if f.atReplan != nil {
				f.atReplan()
			}
		}
		if f.snapsErr != nil {
			return nil, f.snapsErr
		}
		if !asJSON {
			return []byte("SNAPID  NAME\n"), nil
		}

		return []byte(snapLS(f.snaps)), nil
	case slices.Contains(args, "image-meta") && slices.Contains(args, "list"):
		if f.metadataErr != nil {
			return nil, f.metadataErr
		}
		if !asJSON {
			return []byte("There are 0 metadata on this image.\n"), nil
		}

		return []byte(f.metadata), nil
	case slices.Contains(args, "children"):
		snapshot := args[len(args)-1]
		if err := f.childrenErr[snapshot]; err != nil {
			return nil, err
		}
		if f.childrenRaw != "" {
			return []byte(f.childrenRaw), nil
		}
		if !asJSON {
			return []byte(strings.ReplaceAll(f.children[snapshot], `"`, "")), nil
		}

		var listed []string
		if c := f.children[snapshot]; c != "" {
			listed = append(listed, c)
		}
		if c := f.trashed[snapshot]; c != "" && slices.Contains(args, "--all") {
			listed = append(listed, c)
		}

		return []byte("[" + strings.Join(listed, ",") + "]"), nil
	case slices.Contains(args, "snap") && (slices.Contains(args, "rm") || slices.Contains(args, "unprotect")):
		_, name, found := strings.Cut(args[len(args)-1], "billet-images/ubuntu-2404-x64@")
		if !found || name == "" {
			return nil, cacheExitError{code: 2, message: "rbd: error opening image: (2) No such file or directory"}
		}
		if slices.Contains(args, "rm") {
			f.snaps = slices.DeleteFunc(f.snaps, func(s fakeSnap) bool { return s.name == name })
		}

		return nil, nil
	}

	return f.base.run(ctx, bin, args)
}

// untrackedClient is a client whose rbd is f.
func untrackedClient(t *testing.T, f *untrackedFake) *Client {
	t.Helper()

	f.base = &importFake{}
	c := importClient(t, f.base)
	c.run = f.run

	return c
}

// referenceSnaps are the reference image's snapshots as `rbd snap ls` gave them on
// 2026-12-05, cut to g1, one August generation and the newest.
func referenceSnaps() []fakeSnap {
	return []fakeSnap{
		{name: "g1", id: 7, size: 2147483648},
		{name: "g20260818160735", id: 26, size: 4831838208},
		{name: "g20261203023255", id: 180, size: 112948412416},
	}
}

// AN UNTRACKED SNAPSHOT IS TAKEN ONLY WHEN NOTHING NAMES, PINS OR CLONES IT AND IT IS
// NOT THE NEWEST, generations and completion roots are never the plan's at all, and
// what it plans carries each snapshot's size and protection (#1525).
func TestAnUntrackedSnapshotIsTakenOnlyWhenNothingHoldsIt(t *testing.T) {
	t.Parallel()

	const image = "ubuntu-2404-x64"
	snaps := append(referenceSnaps(),
		fakeSnap{name: "pinned", id: 40}, fakeSnap{name: "keyed", id: 41}, fakeSnap{name: "valued", id: 42},
		fakeSnap{name: "cloned", id: 43}, fakeSnap{name: "trashed", id: 45, size: 3, protected: true},
		fakeSnap{name: "c20260901000000", id: 44}, fakeSnap{name: "latest", id: 999})

	f := &untrackedFake{snaps: snaps,
		metadata: `{"billet.note.keyed":"x","billet.last_build_generation":"valued",` +
			`"billet.verified.g20260818160735":"2026-08-18T16:08:02Z"}`,
		children: map[string]string{"billet-images/" + image + "@cloned": `{"pool":"billet-cache",` +
			`"pool_namespace":"","image":"cache-v-1","id":"e1","trash":false}`},
		trashed: map[string]string{"billet-images/" + image + "@trashed": `{"pool":"billet-cache",` +
			`"pool_namespace":"","image":"cache-v-2","id":"e2","trash":true}`}}
	c := untrackedClient(t, f)

	plan, err := c.PlanUntracked(t.Context(), image, []string{image + "@pinned", "other@g1"})
	if err != nil {
		t.Fatalf("PlanUntracked: %v", err)
	}

	got := map[string]UntrackedSnapshot{}
	for _, item := range plan {
		got[item.Name] = item
	}

	want := map[string]string{
		"g1":      "",
		"pinned":  "a tier pins it",
		"keyed":   "the image's metadata names it",
		"valued":  "the image's metadata names it",
		"cloned":  "1 clone(s) read it, billet-cache/cache-v-1 among them",
		"trashed": "1 clone(s) read it, billet-cache/cache-v-2 (in the trash) among them",
		"latest":  "it is the image's newest snapshot",
	}
	if len(got) != len(want) {
		t.Errorf("planned %v, want only the untracked snapshots %v", got, want)
	}
	for name, reason := range want {
		if item, ok := got[name]; !ok || item.Reason != reason {
			t.Errorf("%s planned as %+v (%t), want the reason %q", name, item, ok, reason)
		}
	}

	if g1, trashed := got["g1"], got["trashed"]; g1.ID != 7 || g1.Size != 2147483648 || g1.Protected ||
		trashed.ID != 45 || trashed.Size != 3 || !trashed.Protected {
		t.Errorf("g1 planned as %+v and trashed as %+v, want their ids, sizes and protection as listed", g1, trashed)
	}

	sizes, err := c.SnapshotSizes(t.Context(), image)
	if err != nil || sizes["g1"] != 2147483648 || sizes["g20261203023255"] != 112948412416 {
		t.Errorf("SnapshotSizes = %v, %v; want each snapshot's provisioned size", sizes, err)
	}
}

// A READ IT CANNOT MAKE REFUSES THE WHOLE PLAN, a clone list of json null or of no json
// included: a snapshot it could not judge is never taken.
func TestAnUntrackedPlanRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	const g1 = "billet-images/ubuntu-2404-x64@g1"
	for name, tc := range map[string]struct {
		f    untrackedFake
		want string
	}{
		"the clones unread": {f: untrackedFake{childrenErr: map[string]error{g1: errors.New("rbd: timed out")}},
			want: "read the clones of " + g1},
		"the clones json null": {f: untrackedFake{childrenRaw: "null"}, want: "did not list the clones of"},
		"the clones not json":  {f: untrackedFake{childrenRaw: "p/i\n"}, want: "did not list the clones of"},
		"the metadata unread": {f: untrackedFake{metadataErr: errors.New("rbd: timed out")},
			want: "read the metadata of billet-images/ubuntu-2404-x64"},
		"the metadata json null": {f: untrackedFake{metadata: "null"}, want: "as a json object"},
		"the snapshots unread": {f: untrackedFake{snapsErr: errors.New("rbd: timed out")},
			want: "list the snapshots of billet-images/ubuntu-2404-x64"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tc.f
			f.snaps = referenceSnaps()
			if f.metadata == "" {
				f.metadata = "{}"
			}
			c := untrackedClient(t, &f)

			if plan, err := c.PlanUntracked(t.Context(), "ubuntu-2404-x64", nil); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("PlanUntracked = %+v, %v; want it refused: %q", plan, err, tc.want)
			}
		})
	}
}

// THE REAP REPLANS UNDER THE PUBLISH LOCK, WHICH IT RELEASES, AND TAKES ONLY WHAT BOTH
// PLANS TAKE UNDER ONE ID: a clone made since the preview, a snapshot made again under
// its name, or one the preview kept that the replan would take, keeps it; a protected
// one is unprotected before it is removed, and an unprotected one is not.
func TestTheUntrackedReapTakesOnlyWhatItShowedAndStillMay(t *testing.T) {
	t.Parallel()

	const image = "ubuntu-2404-x64"
	f := &untrackedFake{metadata: "{}", snaps: []fakeSnap{
		{name: "g1", id: 7, protected: true}, {name: "plain", id: 6}, {name: "cloned-since", id: 8},
		{name: "remade", id: 9}, {name: "was-newest", id: 300},
	}}
	c := untrackedClient(t, f)

	plan, err := c.PlanUntracked(t.Context(), image, nil)
	if err != nil {
		t.Fatalf("PlanUntracked: %v", err)
	}

	f.atReplan = func() {
		f.children = map[string]string{"billet-images/" + image + "@cloned-since": `{"pool":"p","image":"i"}`}
		f.snaps[3].id = 99
		f.snaps = append(f.snaps, fakeSnap{name: "g20261203023255", id: 500})
	}

	removed, err := c.ReapUntracked(t.Context(), image, plan, nil)
	if err != nil {
		t.Fatalf("ReapUntracked: %v", err)
	}

	if !slices.Equal(removed, []string{"g1", "plain"}) {
		t.Errorf("removed %v, want g1 and plain alone", removed)
	}

	if !f.lockedAtReplan || f.base.lockTaken != "" {
		t.Errorf("the publish lock was held at the replan %t and is held after it %q; want held, then released",
			f.lockedAtReplan, f.base.lockTaken)
	}

	unprotected, removedAt := map[string]int{}, map[string]int{}
	for i, call := range f.calls {
		target := call[len(call)-1]
		switch {
		case slices.Contains(call, "unprotect"):
			unprotected[target] = i
		case slices.Contains(call, "snap") && slices.Contains(call, "rm"):
			removedAt[target] = i
		}
	}

	g1, plain := "billet-images/"+image+"@g1", "billet-images/"+image+"@plain"
	if at, ok := unprotected[g1]; !ok || at > removedAt[g1] {
		t.Errorf("g1 unprotected at %d (%t), removed at %d; want it unprotected first", at, ok, removedAt[g1])
	}
	if _, ok := unprotected[plain]; ok {
		t.Errorf("an unprotected snapshot was unprotected: %v", unprotected)
	}
}

// A REAP THAT CANNOT TAKE THE PUBLISH LOCK REMOVES NOTHING, and says why.
func TestAnUntrackedReapRemovesNothingWithoutThePublishLock(t *testing.T) {
	t.Parallel()

	f := &untrackedFake{metadata: "{}", snaps: referenceSnaps()}
	c := untrackedClient(t, f)

	plan, err := c.PlanUntracked(t.Context(), "ubuntu-2404-x64", nil)
	if err != nil {
		t.Fatalf("PlanUntracked: %v", err)
	}

	f.base.lockHeld = "another-holder"
	removed, err := c.ReapUntracked(t.Context(), "ubuntu-2404-x64", plan, nil)
	if err == nil || !strings.Contains(err.Error(), "because the publish lock is held") || len(removed) != 0 {
		t.Errorf("ReapUntracked = %v, %v; want it refused, nothing removed", removed, err)
	}

	for _, call := range f.calls {
		if slices.Contains(call, "snap") && slices.Contains(call, "rm") {
			t.Errorf("ran %v without the publish lock", call)
		}
	}
}
