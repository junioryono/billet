package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// THE HOME'S DOCUMENT IS KEPT WHOLE IN A DIRECTORY ITS OWNER ALONE ENTERS, and read back
// only from one (#514): an aborted suspend mounts the home again from it, so a directory
// another may enter, a link in its place, or a document of no size is refused rather than
// mounted from, and none kept is a guest that was never handed a home.
func TestTheHomesDocumentIsKeptOnlyWhereItsOwnerAloneReaches(t *testing.T) {
	t.Parallel()

	uid := uint32(os.Getuid())
	held := heldHome{dir: filepath.Join(t.TempDir(), "home"), uid: uid}

	if _, kept, err := held.document(); err != nil || kept {
		t.Fatalf("nothing kept read back as kept=%v, %v", kept, err)
	}

	if err := held.hold([]byte(`{"kind":"cephfs"}`)); err != nil {
		t.Fatalf("hold: %v", err)
	}

	if err := held.hold([]byte(`{"kind":"nfs"}`)); err != nil {
		t.Fatalf("hold again: %v", err)
	}

	got, kept, err := held.document()
	if err != nil || !kept || !bytes.Equal(got, []byte(`{"kind":"nfs"}`)) {
		t.Fatalf("read back %q kept=%v, %v; want the last document held", got, kept, err)
	}

	info, err := os.Stat(held.dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory is %v, %v; want 0700", info, err)
	}

	if err := os.Chmod(held.dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.document(); err == nil {
		t.Error("a directory its group may enter was read from")
	}

	if err := held.hold([]byte("x")); err == nil {
		t.Error("a document was kept in a directory its group may enter")
	}

	if err := os.Chmod(held.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, _, err := (heldHome{dir: held.dir, uid: uid + 1}).document(); err == nil {
		t.Error("a directory another account owns was read from")
	}

	link := heldHome{dir: filepath.Join(t.TempDir(), "link"), uid: uid}
	if err := os.Symlink(held.dir, link.dir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := link.document(); err == nil {
		t.Error("a link in the directory's place was followed")
	}

	if err := os.WriteFile(filepath.Join(held.dir, heldHomeDocument), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.document(); err == nil {
		t.Error("a document of no size was read as one")
	}
}

// AN ABORTED SUSPEND'S REMOUNT IN A GUEST NEVER HANDED A HOME IS NOTHING TO DO, and an
// unmount whose document cannot be read is refused before anything is unmounted.
func TestARemountWithNoHomeKeptIsNothingAndAnUnreadableOneRefusesTheUnmount(t *testing.T) {
	t.Parallel()

	uid := uint32(os.Getuid())
	w := suspendWorkloads{home: filepath.Join(t.TempDir(), "mount"), held: heldHome{dir: filepath.Join(t.TempDir(),
		"none"), uid: uid}}

	if err := w.RemountHome(t.Context()); err != nil {
		t.Fatalf("a remount with no home kept answered %v", err)
	}

	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}

	w.held = heldHome{dir: open, uid: uid}
	if err := w.UnmountHome(t.Context()); err == nil {
		t.Fatal("an unmount whose kept document cannot be trusted went ahead")
	}
}
