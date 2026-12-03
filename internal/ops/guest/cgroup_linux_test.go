//go:build linux

package guest

import (
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// EVENTS ARE READ ONLY THROUGH A DESCRIPTOR THE KERNEL SAYS IS ON cgroup2: a unit directory
// on any other filesystem holding a file of the right name answers errNotCgroup2, an absent
// one iofs.ErrNotExist, and a link in its place is not followed.
func TestCgroupEventsAreReadOnlyFromCgroup2(t *testing.T) {
	t.Parallel()

	unit := t.TempDir()
	if err := os.WriteFile(filepath.Join(unit, "cgroup.events"), []byte("populated 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := readCgroupEvents(unit, maxCgroupEvents); !errors.Is(err, errNotCgroup2) {
		t.Errorf("events on another filesystem answered %v, want errNotCgroup2", err)
	}

	if _, err := readCgroupEvents(filepath.Join(t.TempDir(), "gone"), maxCgroupEvents); !errors.Is(err,
		iofs.ErrNotExist) {
		t.Errorf("an absent unit answered %v, want ErrNotExist", err)
	}

	// A DANGLING LINK IN THE EVENTS' PLACE: held as the link itself it is on the temporary
	// filesystem, refused as not cgroup2; followed, it would be absent.
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), filepath.Join(linked, "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if _, err := readCgroupEvents(linked, maxCgroupEvents); !errors.Is(err, errNotCgroup2) {
		t.Errorf("a link in the events' place answered %v, want errNotCgroup2 (it was followed)", err)
	}

	if v2, err := isCgroup2(unit); err != nil || v2 {
		t.Errorf("isCgroup2 of a temporary directory = %t, %v", v2, err)
	}
}

// A REAL cgroup2 DIRECTORY'S EVENTS ARE READ, where the host has one: the fixture is judged
// by the kernel's own statfs, never by the code under test, so a broken isCgroup2 fails here
// rather than skipping.
func TestARealCgroup2UnitsEventsAreRead(t *testing.T) {
	t.Parallel()

	const slice = "/sys/fs/cgroup/system.slice"

	var fs unix.Statfs_t
	if err := unix.Statfs(slice, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		t.Skipf("this host has no cgroup2 system.slice to read (%v)", err)
	}

	if v2, err := isCgroup2(slice); err != nil || !v2 {
		t.Errorf("isCgroup2(%s) = %t, %v on a cgroup2 directory", slice, v2, err)
	}

	raw, err := readCgroupEvents(slice, maxCgroupEvents)
	if err != nil {
		t.Fatalf("readCgroupEvents(%s) = %v", slice, err)
	}

	if got := sessionFromEvents(raw); got == "" || got == "unknown" {
		t.Errorf("the system slice's events read as %q: %q", got, raw)
	}
}
