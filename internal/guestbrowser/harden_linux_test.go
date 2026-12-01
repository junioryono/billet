//go:build linux

package guestbrowser

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// chromeTree is a billet image's Chrome as GitHub's modes leave it (#1022): its directory,
// the ones above it, its program, a library and a locale writable by every account, and a
// link beside the program. It answers the program's path.
func chromeTree(t *testing.T) (string, string) {
	t.Helper()

	base := t.TempDir()
	dir := filepath.Join(base, "opt", "google", "chrome")

	if err := os.MkdirAll(filepath.Join(dir, "locales"), 0o755); err != nil {
		t.Fatal(err)
	}

	for name, mode := range map[string]os.FileMode{
		"chrome": 0o777, "libvulkan.so.1": 0o666, filepath.Join("locales", "en-US.pak"): 0o666,
	} {
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte("x"), mode); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("chrome", filepath.Join(dir, "google-chrome")); err != nil {
		t.Fatal(err)
	}

	// THE MODES SET, not left to the umask.
	for path, mode := range map[string]os.FileMode{
		filepath.Join(base, "opt"): 0o777, filepath.Join(base, "opt", "google"): 0o777, dir: 0o777,
		filepath.Join(dir, "locales"): 0o777, filepath.Join(dir, "chrome"): 0o777,
		filepath.Join(dir, "libvulkan.so.1"): 0o666, filepath.Join(dir, "locales", "en-US.pak"): 0o666,
	} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	return base, filepath.Join(dir, "chrome")
}

// mode is path's mode bits, sticky among them, without following a link.
func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.Mode() & (fs.ModePerm | fs.ModeSticky | fs.ModeSymlink)
}

// CHROME'S PATH IS TAKEN, AND THEN THE ENGINE RUNS IT (#1022): a billet image's Chrome, which
// the engine's check refuses, is accepted once every directory above Chrome's own that
// another account may write is sticky, still writable, and Chrome's own directory and
// everything in it is writable by its owner alone; a link is left as it is.
func TestHardenTakesChromesPathForTheEngine(t *testing.T) {
	t.Parallel()

	base, chrome := chromeTree(t)
	owner := uint32(os.Getuid())

	if ok, err := executable(chrome, owner); err == nil && ok {
		t.Fatal("the engine runs a Chrome every account may write, so this test proves nothing")
	}

	if err := harden(chrome, owner); err != nil {
		t.Fatalf("harden: %v", err)
	}

	dir := filepath.Dir(chrome)

	for path, want := range map[string]fs.FileMode{
		filepath.Join(base, "opt"):           0o777 | fs.ModeSticky,
		filepath.Join(base, "opt", "google"): 0o777 | fs.ModeSticky,
		dir:                                  0o755,
		chrome:                               0o755,
		filepath.Join(dir, "libvulkan.so.1"): 0o644,
		filepath.Join(dir, "locales"):        0o755,
		filepath.Join(dir, "locales", "en-US.pak"): 0o644,
		filepath.Join(dir, "google-chrome"):        0o777 | fs.ModeSymlink,
	} {
		if got := mode(t, path); got != want {
			t.Errorf("%s is %v, want %v", path, got, want)
		}
	}

	if ok, err := executable(chrome, owner); err != nil || !ok {
		t.Errorf("the engine's check of the taken path = %t, %v, want it accepted", ok, err)
	}

	// TAKEN AGAIN, NOTHING CHANGES.
	if err := harden(chrome, owner); err != nil {
		t.Errorf("harden asked again: %v", err)
	}
}

// A PATH THAT CANNOT BE TAKEN IS REFUSED, and the engine is never asked to run it: a
// directory on the way that is a link, a name in Chrome's directory that is neither a file,
// a directory nor a link, a path that is not absolute and clean, and a Chrome that is
// not there.
func TestHardenRefusesAPathItCannotTake(t *testing.T) {
	t.Parallel()

	owner := uint32(os.Getuid())

	t.Run("a link on the way", func(t *testing.T) {
		t.Parallel()

		base, chrome := chromeTree(t)

		moved := filepath.Join(base, "elsewhere")
		if err := os.Rename(filepath.Join(base, "opt"), moved); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(moved, filepath.Join(base, "opt")); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner); err == nil {
			t.Error("a path through a link was taken")
		}

		if got := mode(t, filepath.Join(moved, "google", "chrome", "chrome")); got != 0o777 {
			t.Errorf("what the link leads to was changed to %v", got)
		}
	})

	t.Run("a FIFO in Chrome's directory", func(t *testing.T) {
		t.Parallel()

		_, chrome := chromeTree(t)

		if err := syscall.Mkfifo(filepath.Join(filepath.Dir(chrome), "pipe"), 0o666); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner); err == nil {
			t.Error("a directory holding a FIFO was taken")
		}
	})

	for name, path := range map[string]string{"relative": "opt/google/chrome/chrome", "unclean": "/opt/../chrome",
		"the root": "/"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if err := harden(path, owner); err == nil {
				t.Errorf("%q was taken", path)
			}
		})
	}

	t.Run("no Chrome", func(t *testing.T) {
		t.Parallel()

		_, chrome := chromeTree(t)

		if err := os.Remove(chrome); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner); !errors.Is(err, ErrChromeAbsent) {
			t.Errorf("harden of a missing Chrome = %v, want ErrChromeAbsent", err)
		}
	})
}
