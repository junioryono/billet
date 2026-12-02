package guestclone

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A REMOVAL NEVER REACHES THROUGH A BIND MOUNT (#1150): a directory of the same filesystem
// bound into the staging directory has the staging directory's device number, so only a
// resolution that crosses no mount keeps its files. Root only, since it mounts.
func TestARemovalNeverReachesThroughABindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("binding a directory needs root")
	}

	root := t.TempDir()
	source := filepath.Join(root, "elsewhere")
	inner := filepath.Join(root, stagingName, "inner")

	for _, d := range []string{source, inner} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	precious := filepath.Join(source, "precious")
	if err := os.WriteFile(precious, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount(source, inner, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind %s: %v", source, err)
	}

	t.Cleanup(func() {
		if err := unix.Unmount(inner, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount %s: %v", inner, err)
		}
	})

	fd, err := openDir(unix.AT_FDCWD, root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}

	if err := removeTree(fd, stagingName, devOf(&st)); err == nil {
		t.Error("a staging directory holding a mount was removed whole")
	}

	if body, err := os.ReadFile(precious); err != nil || string(body) != "kept" {
		t.Fatalf("the bound directory's file is %q (%v) after the removal, want it kept", body, err)
	}
}
