package firecracker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// noClaims fails t if any uid or tap claim is left.
func noClaims(t *testing.T, h *harness) {
	t.Helper()

	for _, kind := range []string{"uids", "taps"} {
		entries, err := os.ReadDir(h.p.claimsDir(kind))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				t.Errorf("the %s claim %s was left", kind, e.Name())
			}
		}
	}
}

// A JAIL RECORDS THE STORE ITS ROOT DISK WAS MADE IN, BEFORE IT IS (#1285), and a launch whose
// store cannot be named, or is named as nothing, is refused before any clone, leaving no jail
// and no claim.
func TestALaunchRecordsTheStoreItsRootDiskIsMadeIn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"

	var recorded string

	h.disk.onClone = func() {
		if res, err := resourcesOf(h.p.jailFor(theInstance)); err == nil {
			recorded = res.RootStore
		}
	}

	h.launch(t)

	if recorded != "ceph:aaaa/billet-cache" {
		t.Fatalf("the store recorded when the clone was made = %q, want the disk's", recorded)
	}

	for name, fail := range map[string]func(*fakeDisk){
		"cannot be read": func(d *fakeDisk) { d.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out") },
		"names nothing":  func(d *fakeDisk) { d.rootStore = "\x00" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			refused := newHarness(t)
			fail(refused.disk)

			if name == "names nothing" {
				refused.p.disk = emptyStoreDisk{refused.disk}
			}

			if _, err := refused.p.Launch(t.Context(), aSpec()); err == nil ||
				!strings.Contains(err.Error(), "name the store") {
				t.Fatalf("a launch whose store %s = %v, want it refused naming the store", name, err)
			}

			refused.disk.mu.Lock()
			cloned := slices.Clone(refused.disk.cloned)
			refused.disk.mu.Unlock()

			if len(cloned) != 0 {
				t.Fatalf("a launch whose store %s cloned %v", name, cloned)
			}

			if _, err := os.Stat(refused.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the refused launch's jail was left: %v", err)
			}

			noClaims(t, refused)
		})
	}
}

// emptyStoreDisk is a root disk that names where its clones are made as nothing.
type emptyStoreDisk struct{ *fakeDisk }

func (emptyStoreDisk) RootStoreID(context.Context) (string, error) { return "", nil }

// storeRecordingDisk is a root disk that makes its clone in store, recording it through the
// launch's callback first (#707); recordedAt is the jail's record when the clone was
// asked, and recordedDiscards each discard by the jail's record.
type storeRecordingDisk struct {
	*fakeDisk
	store string

	mu               sync.Mutex
	recordedAt       string
	recordedDiscards []string
	jail             func() string
}

func (d *storeRecordingDisk) CloneRootRecording(
	ctx context.Context, image, name string, capacity config.ByteSize, record func(string) error,
) (string, error) {
	if err := record(d.store); err != nil {
		return "", err
	}

	d.mu.Lock()
	d.recordedAt = d.jail()
	d.mu.Unlock()

	return d.CloneRoot(ctx, image, name, capacity)
}

func (d *storeRecordingDisk) DiscardRootRecorded(ctx context.Context, name, recorded string) error {
	d.mu.Lock()
	d.recordedDiscards = append(d.recordedDiscards, name+"@"+recorded)
	d.mu.Unlock()

	return d.DiscardRoot(ctx, name)
}

// A ROOT DISK MADE ELSEWHERE THAN ITS DISK FIRST NAMED IS RECORDED WHERE IT IS MADE
// BEFORE IT IS (#707), so a teardown by a node configured since, or by an older
// binary, discards it there; and a teardown discards by the jail's record.
func TestALaunchRecordsWhereItsRootDiskIsMadeBeforeIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore, h.disk.rootStoreNow = "thin", "ceph:bbbb/billet-cache"
	disk := &storeRecordingDisk{fakeDisk: h.disk, store: "ceph:bbbb/billet-cache"}
	disk.jail = func() string {
		res, err := resourcesOf(h.p.jailFor(theInstance))
		if err != nil {
			return "unreadable: " + err.Error()
		}

		return res.RootStore
	}
	h.p.disk = disk

	h.launch(t)

	disk.mu.Lock()
	recordedAt := disk.recordedAt
	disk.mu.Unlock()

	if recordedAt != "ceph:bbbb/billet-cache" {
		t.Fatalf("when the clone was asked the jail recorded %q, want the store it is made in", recordedAt)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatal(err)
	}

	disk.mu.Lock()
	discards := slices.Clone(disk.recordedDiscards)
	disk.mu.Unlock()

	if !slices.Equal(discards, []string{theInstance + "@ceph:bbbb/billet-cache"}) {
		t.Errorf("the teardown discarded %v, want by the jail's record", discards)
	}
}

// A ROOT DISK MADE IN ANOTHER STORE IS NOT LET GO OF IN THIS ONE (#1285): a node configured
// since with another cluster or pool keeps the jail, which names the clone, its capture's
// generations and its fork's view, for a person to decide, touching none of them, as it does
// when it cannot tell or its disk cannot say; a clone that holds wherever it was recorded, a
// thin volume, is discarded.
func TestARootDiskIsDiscardedOnlyInTheStoreItWasMadeIn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		now   string
		local bool
		err   error
		plain bool
		want  string
	}{
		"the same store":         {now: "ceph:aaaa/billet-cache"},
		"another store":          {now: "ceph:bbbb/billet-cache", want: "the store is ceph:bbbb/billet-cache now"},
		"another pool":           {now: "ceph:aaaa/other-pool", want: "the store is ceph:aaaa/other-pool now"},
		"could not tell":         {err: errors.New("ceph: read the cluster's fsid: timed out"), want: "timed out"},
		"a disk that cannot say": {plain: true, want: "cannot say where"},
		"held wherever recorded": {local: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.rootStore = "ceph:aaaa/billet-cache"
			h.launch(t)

			j := h.p.jailFor(theInstance)

			// WHAT A REFUSAL MUST LEAVE NAMED: a capture's generation and a fork's view.
			if c.want != "" {
				res, err := resourcesOf(j)
				if err != nil {
					t.Fatal(err)
				}

				res.Captures, res.ForkView, res.Checkout = []string{"g20261203000000"}, theForkView(), "workspace-1"

				if err := h.p.writeResources(j, res); err != nil {
					t.Fatal(err)
				}
			}

			h.disk.mu.Lock()
			h.disk.rootStoreNow, h.disk.rootStoreLocal, h.disk.rootStoreErr = c.now, c.local, c.err
			h.disk.mu.Unlock()

			if c.plain {
				h.p.disk = plainDisk{h.disk}
			}

			_, err := h.p.Destroy(t.Context(), theInstance)

			h.disk.mu.Lock()
			discarded := slices.Contains(h.disk.discarded, theInstance)
			removed := slices.Clone(h.disk.removedGenerations)
			asked := slices.Clone(h.disk.rootStoreAsked)
			h.disk.mu.Unlock()

			_, statErr := os.Stat(j.dir())

			if c.want == "" {
				if err != nil || !discarded || !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("Destroy = %v, discarded %t, jail %v; want it discarded and gone", err, discarded, statErr)
				}

				if !slices.Equal(asked, []string{theInstance}) {
					t.Fatalf("the store was asked about %q, want the lease's own root disk", asked)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Destroy = %v, want it refused: %s", err, c.want)
			}

			if discarded || statErr != nil || len(removed) != 0 {
				t.Fatalf("a refused Destroy discarded %t, removed the generations %v, jail %v; want none touched and "+
					"the jail kept", discarded, removed, statErr)
			}

			released := slices.ContainsFunc(h.disk.calledViews(), func(call string) bool {
				return strings.HasPrefix(call, "release ")
			})

			if res, err := resourcesOf(j); err != nil || res.ForkView != theForkView() || released {
				t.Fatalf("a refused Destroy let go of its fork's view: %+v, %v, %v", res, err, h.disk.calledViews())
			}

			if calls := h.disk.calledVolumes(); len(calls) != 0 {
				t.Fatalf("a refused Destroy let go of its checkout: %v", calls)
			}
		})
	}
}

// A JAIL WHOSE DISK IS DISCARDED LETS GO OF NOTHING AGAIN (#1285): a Destroy after one whose jail
// would not go skips its store whole, rather than ask a store configured since and discard there
// by name, and finishes.
func TestADiscardedRootDiskIsNotLetGoOfAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	// A CHECKOUT AND A CAPTURE'S GENERATION, which the first pass lets go of and the retry does
	// not ask about again.
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Checkout, res.Captures = "workspace-1", []string{"g20261203000000"}
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	var refused bool

	h.p.removeJailFn = func(j jail) error {
		if !refused {
			refused = true

			return errors.New("firecracker: remove the jail: device or resource busy")
		}

		return j.remove()
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy whose jail would not go succeeded")
	}

	h.disk.mu.Lock()
	generations := len(h.disk.removedGenerations)
	h.disk.mu.Unlock()

	volumes := len(h.disk.calledVolumes())

	h.disk.mu.Lock()
	removed := slices.Clone(h.disk.removedGenerations)
	h.disk.mu.Unlock()

	if !slices.Equal(removed, []string{theInstance + "@g20261203000000"}) ||
		!slices.Contains(h.disk.calledVolumes(), "unmap workspace-1 "+h.p.owner) {
		t.Fatalf("the first pass removed %v and called %v, want its generation removed and its checkout unmapped",
			removed, h.disk.calledVolumes())
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retry, its disk discarded before the store was configured anew: %v", err)
	}

	h.disk.mu.Lock()
	discards := 0

	for _, name := range h.disk.discarded {
		if name == theInstance {
			discards++
		}
	}

	asked := len(h.disk.rootStoreAsked)
	h.disk.mu.Unlock()

	h.disk.mu.Lock()
	generations = len(h.disk.removedGenerations) - generations
	h.disk.mu.Unlock()

	if again := len(h.disk.calledVolumes()) - volumes; again != 0 || generations != 0 {
		t.Fatalf("the retry made %d checkout calls and removed %d generations again, want none", again, generations)
	}

	if discards != 1 || asked != 1 {
		t.Fatalf("the disk was discarded %d times and the store asked %d times over both, want once each: the "+
			"retry lets go of nothing again", discards, asked)
	}
}

// A CAPTURE ASKS WHERE ITS CLONE WAS MADE EVERY TIME (#1285), its first among them: what it
// flushes and publishes is that clone's.
func TestAFirstCaptureAsksWhereItsCloneWasMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil || len(res.Captures) != 0 {
		t.Fatalf("the launch's record = %+v, %v, want no capture yet", res, err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.recordCaptureGeneration(t.Context(), h.disk, j, res); err == nil ||
		!strings.Contains(err.Error(), "the store is ceph:bbbb/billet-cache now") {
		t.Fatalf("a first capture on a node whose store changed = %v, want it refused", err)
	}
}

// A FORK LETS GO OF ITS VIEW ONLY WHERE ITS DISK WAS MADE (#1285), as its teardown does.
func TestAForkLetsGoOfItsViewOnlyWhereItsDiskWasMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.ForkView, res.ForkFrom = theForkView(), "view-1"
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if err := h.p.releaseForkViewOf(t.Context(), theInstance, "view-1"); err == nil ||
		!strings.Contains(err.Error(), "the store is ceph:bbbb/billet-cache now") {
		t.Fatalf("a fork's release of its view on a node whose store changed = %v, want it refused", err)
	}

	if res, err := resourcesOf(j); err != nil || res.ForkView != theForkView() {
		t.Fatalf("the refused release forgot the fork's view: %+v, %v", res, err)
	}
}

// A FAILED LAUNCH'S ROOT DISK IS DISCARDED ONLY IN THE STORE IT WAS MADE IN TOO (#1285): its
// unwind keeps the jail, which names the clone, rather than discard in another store.
func TestAnUnwindDiscardsOnlyInTheStoreItsRootDiskWasMadeIn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"

	// THE STORE ANOTHER ONCE THE CLONE IS MADE (onClone runs under the fake's lock).
	h.disk.onClone = func() { h.disk.rootStoreNow = "ceph:bbbb/billet-cache" }

	h.refuse = func(bin string, args []string) error {
		if bin == ipBinary && slices.Contains(args, "master") {
			return errors.New("RTNETLINK answers: Operation not permitted")
		}

		return nil
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil ||
		!strings.Contains(err.Error(), "the store is ceph:bbbb/billet-cache now") {
		t.Fatalf("a launch whose store changed before its unwind = %v, want the unwind refused for it", err)
	}

	h.disk.mu.Lock()
	discarded := slices.Contains(h.disk.discarded, theInstance)
	h.disk.mu.Unlock()

	if discarded {
		t.Fatal("a failed launch's root disk was discarded in a store other than the one it was made in")
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Fatalf("the jail that names the clone went: %v", err)
	}
}

// A CAPTURE SETTLES ITS EARLIER GENERATIONS ONLY WHERE ITS CLONE WAS MADE (#1285), as a teardown
// removes them: a builder's retry on a node configured since with another store removes none.
func TestACaptureSettlesItsGenerationsOnlyWhereItsCloneWasMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Captures = []string{"g20261203000000"}
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.recordCaptureGeneration(t.Context(), h.disk, j, res); err == nil ||
		!strings.Contains(err.Error(), "the store is ceph:bbbb/billet-cache now") {
		t.Fatalf("a capture's settling on a node whose store changed = %v, want it refused", err)
	}

	h.disk.mu.Lock()
	removed := slices.Clone(h.disk.removedGenerations)
	h.disk.mu.Unlock()

	if len(removed) != 0 {
		t.Fatalf("a capture's settling removed %v in a store other than the one its clone was made in", removed)
	}
}

// A FORK WHOSE VIEW IS LET GO OF ALREADY ANSWERS SO AGAIN (#1285): a release whose answer was lost
// is asked again, with nothing left of the store to ask about.
func TestAForkWhoseViewIsGoneAnswersSoAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.ForkFrom = "view-1"
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if err := h.p.releaseForkViewOf(t.Context(), theInstance, "view-1"); err != nil {
		t.Fatalf("a fork whose view is let go of already = %v, want done", err)
	}
}

// A MARK THAT CANNOT READ THE RECORD WRITES NOTHING (#1285): the caller's copy may be one a
// restore wrote past, and the mark is best-effort.
func TestAMarkThatCannotReadTheRecordWritesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	before, err := os.ReadFile(j.resourceFile())
	if err != nil {
		t.Fatal(err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	// NOT THE RECORD ITS CLAIM WROTE, so it cannot be read as this one's.
	stale := res
	stale.UID++

	h.p.markRootDiscarded(j, &stale)

	after, err := os.ReadFile(j.resourceFile())
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(after, before) {
		t.Fatalf("a mark that could not read the record wrote over it:\nbefore %s\nafter  %s", before, after)
	}
}

// A MARK CHANGES THE RECORD'S FLAG AND NOTHING ELSE (#1285): what a restore wrote since the
// caller took its copy stays.
func TestAMarkChangesOnlyItsFlag(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	stale, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	since := stale
	since.Checkout = "workspace-written-since"

	if err := h.p.writeResources(j, since); err != nil {
		t.Fatal(err)
	}

	h.p.markRootDiscarded(j, &stale)

	got, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if got.RootDiscarded != theInstance || got.Checkout != "workspace-written-since" {
		t.Fatalf("the record after the mark = %+v, want its flag set and what was written since kept", got)
	}
}

// A DISCARD IS THE LEASE'S IT NAMES (#1285): a record that says another lease's root disk is let
// go of, read through a path that is not that lease's, lets go of nothing of this one's.
func TestADiscardRecordedForAnotherLeaseIsNotThisOnes(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.RootDiscarded = "billet-0000000000000000000000000000000b"
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	h.disk.mu.Lock()
	discarded := slices.Contains(h.disk.discarded, theInstance)
	h.disk.mu.Unlock()

	if !discarded {
		t.Fatal("a record naming another lease's discard skipped this lease's")
	}
}

// A LINK UNDER ONE EXECUTABLE'S DIRECTORY DOES NOT HIDE THE JAIL UNDER ANOTHER (#1284).
func TestALinkUnderOneExecutablesDirectoryDoesNotHideTheJail(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	earlier := filepath.Join(h.p.cfg.ChrootBase, "0-firecracker-old")
	if err := os.MkdirAll(earlier, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), filepath.Join(earlier, theInstance)); err != nil {
		t.Fatal(err)
	}

	j, found, err := h.p.findJail(theInstance)
	if err != nil || !found || j.execName != h.p.execName {
		t.Fatalf("findJail = %+v, %t, %v, want the real jail under %s", j, found, err, h.p.execName)
	}
}

// retryingDisk records a store on its first try only, whose generation is gone, and
// sees what the jail on disk records when its retry is asked.
type retryingDisk struct {
	*fakeDisk
	jail func() string

	mu        sync.Mutex
	tries     int
	atRetry   string
	discarded []string
}

func (d *retryingDisk) CloneRootRecording(
	ctx context.Context, image, name string, capacity config.ByteSize, record func(string) error,
) (string, error) {
	d.mu.Lock()
	d.tries++
	try := d.tries
	d.mu.Unlock()

	if try == 1 {
		if err := record("ceph:aaaa/billet-cache"); err != nil {
			return "", err
		}
	} else {
		d.mu.Lock()
		d.atRetry = d.jail()
		d.mu.Unlock()
	}

	return d.CloneRoot(ctx, image, name, capacity)
}

func (d *retryingDisk) DiscardRootRecorded(ctx context.Context, name, recorded string) error {
	d.mu.Lock()
	d.discarded = append(d.discarded, name+"@"+recorded)
	d.mu.Unlock()

	return d.DiscardRoot(ctx, name)
}

// A LAUNCH WHOSE FIRST TRY RECORDED A STORE AND FOUND ITS GENERATION GONE UNDOES THE
// RECORD BEFORE IT RETRIES (#707): what that try may have left in the store is
// discarded there, and the jail on disk records its first store again when the retry
// is asked, so a retry made on the pool is never recorded in the store.
func TestALaunchUndoesAStoreRecordBeforeItRetries(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore, h.disk.rootStoreNow = "thin", "ceph:aaaa/billet-cache"
	h.disk.cloneGone = 1
	h.disk.resolvedAfter = "ubuntu-2404-x64@g2"

	disk := &retryingDisk{fakeDisk: h.disk}
	disk.jail = func() string {
		res, err := resourcesOf(h.p.jailFor(theInstance))
		if err != nil {
			return "unreadable: " + err.Error()
		}

		return res.RootStore
	}
	h.p.disk = disk

	spec := aSpec()
	spec.Image = "ubuntu-2404-x64@verified"
	h.launchSpec(t, spec)

	disk.mu.Lock()
	tries, atRetry, discarded := disk.tries, disk.atRetry, slices.Clone(disk.discarded)
	disk.mu.Unlock()

	if tries != 2 || atRetry != "thin" ||
		!slices.Equal(discarded, []string{theInstance + "@ceph:aaaa/billet-cache"}) {
		t.Errorf("after %d tries the jail recorded %q at the retry, and the store was discarded as %v", tries,
			atRetry, discarded)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.RootStore != "thin" {
		t.Errorf("the launched jail records %q (%v), want the pool", res.RootStore, err)
	}
}
