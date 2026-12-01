package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/secretkeys"
)

// A KEY ARCHIVE'S DESTINATION IS JUDGED AS THE FILESYSTEM RESOLVES IT: a second
// spelling of the identity directory is the identity directory, and a link that leads
// nowhere is refused rather than taken for nothing there.
func TestAKeyArchiveDestinationIsJudgedAsTheFilesystemResolvesIt(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	identity := filepath.Join(root, "server")

	if err := os.Mkdir(identity, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(root, "keys"), identity); err != nil {
		t.Fatalf("a destination beside the identity directory: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(identity, "keys"), identity); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("a destination inside the identity directory: %v, want ErrKeyArchivePlacement", err)
	}

	// A SECOND SPELLING, where the volume answers to one (macOS's is case-insensitive).
	upper := filepath.Join(root, "SERVER")
	if info, err := os.Stat(upper); err == nil && info.IsDir() {
		if err := CheckKeyArchiveDestination(filepath.Join(upper, "keys"), identity); !errors.Is(err,
			ErrKeyArchivePlacement) {
			t.Errorf("the identity directory spelt another way: %v, want ErrKeyArchivePlacement", err)
		}
	} else {
		t.Log("this volume is case-sensitive, so the identity directory has no second spelling to test")
	}

	dangling := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "not-yet"), dangling); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(dangling, "keys"), identity); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("a destination through a link that leads nowhere: %v, want ErrKeyArchivePlacement", err)
	}
}

// THE ONE LOOK BEYOND THE GUARANTEE REFUSES ONLY WHAT IT IDENTIFIES: a destination
// that directly holds a deployment archive is refused, and an entry the look cannot
// read (a manifest that is a link, not JSON, not readable, or in a directory that
// cannot be searched) is passed over, so a directory once written into as root never
// stops a backup.
func TestThePlacementLookRefusesOnlyWhatItIdentifies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	archive := filepath.Join(root, "2026-11-30")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(archive, "manifest.json"), []byte(`{"kind":"billet-deployment-backup"}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := CheckKeyArchiveDestination(root, t.TempDir()); !errors.Is(err, ErrKeyArchivePlacement) {
		t.Errorf("a destination holding a deployment archive: %v, want ErrKeyArchivePlacement", err)
	}

	odd := t.TempDir()

	for name, write := range map[string]func(manifest string) error{
		"a link":           func(m string) error { return os.Symlink(filepath.Join(odd, "elsewhere"), m) },
		"no JSON":          func(m string) error { return os.WriteFile(m, []byte("not json"), 0o600) },
		"a key archive's":  func(m string) error { return os.WriteFile(m, []byte(`{"kind":"`+secretkeys.ArchiveKind+`"}`), 0o600) },
		"unreadable":       func(m string) error { return os.WriteFile(m, []byte(`{"kind":"billet-deployment-backup"}`), 0o000) },
		"in a closed room": func(m string) error { return os.WriteFile(m, []byte(`{"kind":"billet-deployment-backup"}`), 0o600) },
	} {
		dir := filepath.Join(odd, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		if err := write(filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	closed := filepath.Join(odd, "in a closed room")
	if err := os.Chmod(closed, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o700); err != nil {
			t.Errorf("restore the directory's mode: %v", err)
		}
	})

	if os.Geteuid() == 0 {
		return
	}

	if err := CheckKeyArchiveDestination(odd, t.TempDir()); err != nil {
		t.Errorf("a destination beside entries the look cannot read: %v, want them passed over", err)
	}
}

// A HAND-BACK NAMES ONLY WHAT IS THERE AS BILLET MADE IT: nothing when nothing was
// touched, and never a FIFO where a directory should be, which an open would block on.
func TestAHandBackNamesOnlyWhatBilletMade(t *testing.T) {
	t.Parallel()

	identity := t.TempDir()
	dir := secretkeys.Dir(identity)

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	id := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(dir, secretkeys.FileName(id)), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := syscall.Mkfifo(filepath.Join(dir, secretkeys.RetiredName), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	// THE KEY DIRECTORY ALWAYS, the FIFO never, and no file when none was touched.
	if dirs, files := SecretKeyArtefacts(identity, nil); !slices.Equal(dirs, []string{secretkeys.DirName}) ||
		len(files) != 0 {
		t.Errorf("nothing touched named %v %v; want the key directory alone", dirs, files)
	}

	dirs, files := SecretKeyArtefacts(identity, []string{id, strings.Repeat("b", 32)})
	if !slices.Equal(dirs, []string{secretkeys.DirName}) ||
		!slices.Equal(files, []string{filepath.Join(secretkeys.DirName, secretkeys.FileName(id))}) {
		t.Errorf("named %v and %v; want the key directory and the one key file there", dirs, files)
	}
}
