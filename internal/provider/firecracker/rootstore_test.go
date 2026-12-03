package firecracker

import (
	"errors"
	"os"
	"slices"
	"testing"
)

// A JAIL RECORDS THE STORE ITS ROOT DISK WAS MADE IN, BEFORE IT IS (#1285), and a launch whose
// store cannot be named is refused before any clone.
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

	refused := newHarness(t)
	refused.disk.rootStoreErr = errors.New("ceph: read the cluster's fsid: timed out")

	if _, err := refused.p.Launch(t.Context(), aSpec()); err == nil {
		t.Fatal("a launch whose store could not be named succeeded")
	}

	refused.disk.mu.Lock()
	cloned := slices.Clone(refused.disk.cloned)
	refused.disk.mu.Unlock()

	if len(cloned) != 0 {
		t.Fatalf("a launch whose store could not be named cloned %v", cloned)
	}
}

// A ROOT DISK MADE IN ANOTHER STORE IS NOT DISCARDED IN THIS ONE (#1285): a node configured
// since with another cluster or pool keeps the jail, which names the clone, for a person to
// decide, as it does when it cannot tell; a clone it keeps itself, a thin volume, is
// discarded whatever store was recorded.
func TestARootDiskIsDiscardedOnlyInTheStoreItWasMadeIn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		now     string
		local   bool
		err     error
		discard bool
	}{
		"the same store": {now: "ceph:aaaa/billet-cache", discard: true},
		"another store":  {now: "ceph:bbbb/billet-cache"},
		"another pool":   {now: "ceph:aaaa/other-pool"},
		"could not tell": {err: errors.New("ceph: read the cluster's fsid: timed out")},
		"the node's own": {local: true, discard: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.rootStore = "ceph:aaaa/billet-cache"
			h.launch(t)

			h.disk.mu.Lock()
			h.disk.rootStoreNow, h.disk.rootStoreLocal, h.disk.rootStoreErr = c.now, c.local, c.err
			h.disk.mu.Unlock()

			_, err := h.p.Destroy(t.Context(), theInstance)

			h.disk.mu.Lock()
			discarded := slices.Contains(h.disk.discarded, theInstance)
			h.disk.mu.Unlock()

			_, statErr := os.Stat(h.p.jailFor(theInstance).dir())
			kept := statErr == nil

			switch {
			case c.discard && (err != nil || !discarded || kept):
				t.Fatalf("Destroy = %v, discarded %t, jail kept %t; want it discarded and gone", err, discarded, kept)
			case !c.discard && (err == nil || discarded || !kept):
				t.Fatalf("Destroy = %v, discarded %t, jail kept %t; want it refused, nothing discarded, the jail kept",
					err, discarded, kept)
			}
		})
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

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
		t.Fatal("a launch whose tap could not be bridged succeeded")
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
