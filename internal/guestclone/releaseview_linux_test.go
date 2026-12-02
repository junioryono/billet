//go:build linux

package guestclone

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A DIRECTORY THAT IS NO MOUNT POINT, OR NONE AT ALL, IS NOTHING TO LET GO OF, and is never
// asked of the kernel, which refuses an unprivileged caller whether or not it is one.
func TestAViewThatIsNoMountIsNothingToLetGoOf(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for _, path := range []string{dir, filepath.Join(dir, "absent")} {
		if err := ReleaseView(path); err != nil {
			t.Errorf("ReleaseView(%s) = %v, want nothing to let go of", path, err)
		}
	}
}

// A VIEW MOUNTED IS LET GO OF: only root can mount one, so only root can test it.
func TestAViewMountedIsLetGoOf(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("mounting a view needs root")
	}

	dir := filepath.Join(t.TempDir(), "view")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_RDONLY, ""); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		// ALREADY UNMOUNTED by the release under test, which is what it proves; anything left
		// is detached.
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
			t.Errorf("detach the view: %v", err)
		}
	})

	if err := ReleaseView(dir); err != nil {
		t.Fatalf("ReleaseView of a mounted view = %v", err)
	}

	var self, parent unix.Stat_t
	if err := unix.Lstat(dir, &self); err != nil {
		t.Fatal(err)
	}

	if err := unix.Lstat(filepath.Dir(dir), &parent); err != nil {
		t.Fatal(err)
	}

	if self.Dev != parent.Dev {
		t.Error("the view is still mounted after it was let go of")
	}
}
