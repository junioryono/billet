package firecracker

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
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

				res.Captures, res.ForkView = []string{"g20261203000000"}, theForkView()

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

			if res, err := resourcesOf(j); err != nil || res.ForkView != theForkView() || slices.Contains(
				h.disk.calledViews(), "release "+theForkView()) {
				t.Fatalf("a refused Destroy let go of its fork's view: %+v, %v, %v", res, err, h.disk.calledViews())
			}
		})
	}
}

// A JAIL WHOSE DISK IS DISCARDED NAMES NO STORE (#1285): what is gone is gone wherever a node is
// configured, so a jail that then would not go is not kept for a person by a store configured
// before its retry.
func TestADiscardedRootDiskNamesNoStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.rootStore = "ceph:aaaa/billet-cache"
	h.launch(t)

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
	h.disk.rootStoreNow = "ceph:bbbb/billet-cache"
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retry, its disk discarded before the store was configured anew: %v", err)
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
