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

// A DEPLOYMENT ARCHIVE BILLET CANNOT READ IS NOT TAKEN FOR NONE: a manifest there that
// cannot be read refuses the destination that holds it.
func TestADeploymentArchiveThatCannotBeReadIsNotTakenForNone(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	archive := filepath.Join(root, "2026-11-30")

	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	manifest := filepath.Join(archive, "manifest.json")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), manifest); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(root, "keys"), t.TempDir()); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("beside a manifest that cannot be read: %v, want ErrKeyArchivePlacement", err)
	}

	// A KEY ARCHIVE'S MANIFEST, OR ANY OTHER DOCUMENT'S, IS NO DEPLOYMENT ARCHIVE.
	if err := os.Remove(manifest); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if err := os.WriteFile(manifest, []byte(`{"kind":"`+secretkeys.ArchiveKind+`"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := CheckKeyArchiveDestination(root, t.TempDir()); err != nil {
		t.Errorf("a directory of key archives: %v", err)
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

	if dirs, files := SecretKeyArtefacts(identity, nil); len(dirs)+len(files) != 0 {
		t.Errorf("nothing touched named %v %v", dirs, files)
	}

	dirs, files := SecretKeyArtefacts(identity, []string{id, strings.Repeat("b", 32)})
	if !slices.Equal(dirs, []string{secretkeys.DirName}) ||
		!slices.Equal(files, []string{filepath.Join(secretkeys.DirName, secretkeys.FileName(id))}) {
		t.Errorf("named %v and %v; want the key directory and the one key file there", dirs, files)
	}
}
