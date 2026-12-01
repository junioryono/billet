//go:build linux

package guestbrowser

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

	proof := filepath.Join(t.TempDir(), "proof")

	if err := harden(chrome, owner, proof); err != nil {
		t.Fatalf("harden: %v", err)
	}

	// THE PROOF IS WRITTEN once the whole path was taken, and names this Chrome.
	if taken, err := pathTaken(proof, owner, chrome); err != nil || !taken {
		t.Errorf("the proof says Chrome's path was taken %t (%v), want it to", taken, err)
	}

	if taken, err := pathTaken(proof, owner, filepath.Join(base, "other", "chrome")); err != nil || taken {
		t.Errorf("the proof admits another Chrome %t (%v), want it not to", taken, err)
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
	if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err != nil {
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

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err == nil {
			t.Error("a path through a link was taken")
		}

		if got := mode(t, filepath.Join(moved, "google", "chrome", "chrome")); got != 0o777 {
			t.Errorf("what the link leads to was changed to %v", got)
		}
	})

	t.Run("a link that leads out of Chrome's directory", func(t *testing.T) {
		t.Parallel()

		base, chrome := chromeTree(t)

		outside := filepath.Join(base, "outside.so")
		if err := forkSafeWriteFile(outside, []byte("x"), 0o666); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(outside, 0o666); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("../../../outside.so", filepath.Join(filepath.Dir(chrome), "libout.so")); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err == nil {
			t.Error("a directory holding a link out of it was taken")
		}

		if got := mode(t, outside); got != 0o666 {
			t.Errorf("what the link leads to was changed to %v", got)
		}
	})

	t.Run("a link out through a link to its own directory", func(t *testing.T) {
		t.Parallel()

		base, chrome := chromeTree(t)
		dir := filepath.Dir(chrome)

		outside := filepath.Join(filepath.Dir(dir), "outside.so")
		if err := forkSafeWriteFile(outside, []byte("x"), 0o666); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(outside, 0o666); err != nil {
			t.Fatal(err)
		}

		// "here" IS THE DIRECTORY ITSELF, so "here/../outside.so" leaves it while its clean
		// spelling, "outside.so", does not.
		if err := os.Symlink(".", filepath.Join(dir, "here")); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("here/../outside.so", filepath.Join(dir, "libout.so")); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(base, "proof")); err == nil {
			t.Error("a directory holding a link out through a link to itself was taken")
		}

		if got := mode(t, outside); got != 0o666 {
			t.Errorf("what the link leads to was changed to %v", got)
		}
	})

	t.Run("an absolute link", func(t *testing.T) {
		t.Parallel()

		_, chrome := chromeTree(t)

		if err := os.Symlink(chrome, filepath.Join(filepath.Dir(chrome), "absolute")); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err == nil {
			t.Error("a directory holding an absolute link was taken")
		}
	})

	t.Run("a FIFO in Chrome's directory", func(t *testing.T) {
		t.Parallel()

		_, chrome := chromeTree(t)

		if err := syscall.Mkfifo(filepath.Join(filepath.Dir(chrome), "pipe"), 0o666); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err == nil {
			t.Error("a directory holding a FIFO was taken")
		}
	})

	// UNDER THE TEST'S OWN DIRECTORY, so a guard that failed would walk nothing of the host.
	unclean, uncleanChrome := chromeTree(t)

	for name, path := range map[string]string{
		"relative": "no-such-dir-of-the-test/chrome",
		"unclean":  filepath.Join(unclean, "opt") + "/../opt/google/chrome/chrome",
		"the root": "/",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := harden(path, owner, filepath.Join(t.TempDir(), "proof"))
			if err == nil || !strings.Contains(err.Error(), "is not an absolute, clean path") {
				t.Errorf("%q = %v, want it refused as not absolute and clean", path, err)
			}

			if name == "unclean" {
				if got := mode(t, uncleanChrome); got != 0o777 {
					t.Errorf("Chrome under an unclean path was changed to %v", got)
				}
			}
		})
	}

	t.Run("a file with a second name", func(t *testing.T) {
		t.Parallel()

		base, chrome := chromeTree(t)

		outside := filepath.Join(base, "outside.so")
		if err := os.Link(filepath.Join(filepath.Dir(chrome), "libvulkan.so.1"), outside); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); err == nil || !strings.Contains(err.Error(), "another name") {
			t.Errorf("a directory holding a file with a second name = %v, want it refused", err)
		}

		if got := mode(t, outside); got != 0o666 {
			t.Errorf("the file's other name was changed to %v", got)
		}
	})

	t.Run("no Chrome", func(t *testing.T) {
		t.Parallel()

		_, chrome := chromeTree(t)

		if err := os.Remove(chrome); err != nil {
			t.Fatal(err)
		}

		if err := harden(chrome, owner, filepath.Join(t.TempDir(), "proof")); !errors.Is(err, ErrChromeAbsent) {
			t.Errorf("harden of a missing Chrome = %v, want ErrChromeAbsent", err)
		}
	})
}

// A PROGRAM ANOTHER ACCOUNT MAY CHANGE IS NAMED SO, apart from a path the engine could not
// read: the engine answers it as no Chrome, which ends a fork rather than ask again.
func TestAnUntrustedPathIsNamedSo(t *testing.T) {
	t.Parallel()

	_, chrome := chromeTree(t)

	if _, err := executable(chrome, uint32(os.Getuid())); !errors.Is(err, errUntrustedPath) {
		t.Errorf("executable of a Chrome every account may write = %v, want errUntrustedPath", err)
	}
}

// A WALK THAT STOPPED PART-WAY LEAVES NO PROOF, and one from an earlier taking is removed
// first: the engine runs no Chrome without it, whatever the program's own path is.
func TestAWalkThatStoppedLeavesNoProof(t *testing.T) {
	t.Parallel()

	_, chrome := chromeTree(t)
	owner := uint32(os.Getuid())
	proof := filepath.Join(t.TempDir(), "proof")

	if err := os.WriteFile(proof, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Mkfifo(filepath.Join(filepath.Dir(chrome), "pipe"), 0o666); err != nil {
		t.Fatal(err)
	}

	if err := harden(chrome, owner, proof); err == nil {
		t.Fatal("a directory holding a FIFO was taken")
	}

	if _, err := os.Lstat(proof); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a walk that stopped left the proof (%v)", err)
	}
}
