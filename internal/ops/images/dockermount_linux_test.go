//go:build linux

package images

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/containerimage"
)

// realPullMount mounts a fresh ext4 image read-only at <staging>/<dir>/rootfs, from a
// file at file, as a pull does, and takes it down when the test ends.
func realPullMount(t *testing.T, file, mnt string) {
	t.Helper()

	for _, dir := range []string{filepath.Dir(file), mnt} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, args := range [][]string{
		{"truncate", "-s", "16M", file},
		{"mkfs.ext4", "-q", "-F", file},
		{"mount", "-t", "ext4", "-o", "loop,ro,noload", file, mnt},
	} {
		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
	}

	// A MOUNT THE TEST ALREADY TOOK DOWN ANSWERS "not mounted", which is what is wanted.
	t.Cleanup(func() { _ = exec.CommandContext(context.WithoutCancel(t.Context()), "umount", mnt).Run() }) //nolint:errcheck // see above
}

func mounted(t *testing.T, mnt string) bool {
	t.Helper()

	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}

	return strings.Contains(string(info), " "+mnt+" ")
}

// A REAL MOUNT IS TAKEN DOWN ONLY ONCE THE KERNEL SAYS IT IS A PULL'S: a path through a
// link, or a mount of a file from elsewhere, is refused and stays mounted; a pull's
// own is detached; nothing there, or a plain directory, is nothing mounted.
func TestARealRecordedMountIsTakenDownOnlyWhenItIsAPulls(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting needs root")
	}

	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("no mkfs.ext4")
	}

	staging := t.TempDir()

	own := filepath.Join(staging, "pull-1", "rootfs")
	realPullMount(t, filepath.Join(staging, "pull-1", "rootfs.img"), own)

	if err := os.Symlink(filepath.Join(staging, "pull-1"), filepath.Join(staging, "pull-2")); err != nil {
		t.Fatal(err)
	}

	if err := reclaimRecordedMount(filepath.Join(staging, "pull-2", "rootfs")); !errors.Is(err, unix.ELOOP) || !mounted(t, own) {
		t.Fatalf("a path through a link answered %v, mounted %v", err, mounted(t, own))
	}

	other := filepath.Join(staging, "pull-3", "rootfs")
	realPullMount(t, filepath.Join(staging, "elsewhere", "rootfs.img"), other)

	if err := reclaimRecordedMount(other); !errors.Is(err, errNotAPullsMount) || !mounted(t, other) {
		t.Fatalf("a mount of another place's file answered %v, mounted %v", err, mounted(t, other))
	}

	// A STAGING RENAMED WHILE ITS IMAGE IS MOUNTED: nothing at the recorded path is not
	// proof the image is not mounted.
	moved := filepath.Join(staging, "pull-5", "rootfs")
	realPullMount(t, filepath.Join(staging, "pull-5", "rootfs.img"), moved)

	if err := os.Rename(filepath.Join(staging, "pull-5"), filepath.Join(staging, "renamed")); err != nil {
		t.Fatal(err)
	}

	if err := reclaimRecordedMount(moved); err == nil || !strings.Contains(err.Error(), "not where it was recorded") {
		t.Fatalf("a pull's image mounted under a renamed staging answered %v", err)
	}

	if err := exec.CommandContext(t.Context(), "umount", filepath.Join(staging, "renamed", "rootfs")).Run(); err != nil {
		t.Fatal(err)
	}

	if err := reclaimRecordedMount(own); err != nil || mounted(t, own) {
		t.Fatalf("a pull's own mount answered %v, mounted %v", err, mounted(t, own))
	}

	if err := reclaimRecordedMount(own); err != nil {
		t.Fatalf("a mount point with nothing mounted answered %v", err)
	}

	if err := reclaimRecordedMount(filepath.Join(staging, "pull-4", "rootfs")); err != nil {
		t.Fatalf("a path with nothing there answered %v", err)
	}
}

// WHERE A MOUNT IS TAKEN reads as the kernel gives it, in the form a record accepts,
// with no privilege: both are this process's own.
func TestARealMountOriginIsWhatARecordAccepts(t *testing.T) {
	boot, ns, err := mountOrigin()
	if err != nil {
		t.Fatal(err)
	}

	if err := (containerimage.Mount{Point: "/srv/staging/pull-1/rootfs", Boot: boot, Namespace: ns}).Check(); err != nil {
		t.Fatalf("this host's boot %q and namespace %q were refused: %v", boot, ns, err)
	}
}
