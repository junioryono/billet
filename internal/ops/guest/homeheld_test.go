package guest

import (
	"bytes"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestsecrets"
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

	document := filepath.Join(held.dir, heldHomeDocument)

	if err := os.WriteFile(document, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.document(); err == nil {
		t.Error("a document of no size was read as one")
	}

	if err := os.WriteFile(document, make([]byte, maxHeldHome+1), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.document(); err == nil {
		t.Error("a document past its bound was read as one")
	}

	// A LINK IN THE DOCUMENT'S PLACE is never followed, whatever it leads to.
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, []byte(`{"kind":"cephfs"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(document); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, document); err != nil {
		t.Fatal(err)
	}

	if _, _, err := held.document(); err == nil {
		t.Error("a link in the document's place was followed")
	}
}

// THE RECEIVER KEEPS A HOME'S DOCUMENT BEFORE IT MOUNTS IT (#514): a home this guest mounted
// always has the document an aborted suspend mounts it again from, whatever stops the
// receiver between the two. A mount that fails, as one off Linux always does, leaves the
// document kept; and one whose document cannot be kept is never mounted.
func TestTheReceiverKeepsAHomesDocumentBeforeItMounts(t *testing.T) {
	t.Parallel()

	home := agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{
		Server: netip.MustParseAddr("172.16.0.1"), Port: agentauth.NFSPort, FileSystem: "fs-0123456789abcdef0",
		AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001,
	}}

	document, err := home.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	held := heldHome{dir: filepath.Join(t.TempDir(), "held"), uid: uint32(os.Getuid())}
	mount := mountHome(agentguest.HomeOwner{UID: 1001, GID: 1001}, held, slog.New(slog.DiscardHandler))

	// THE MOUNT ITSELF FAILS HERE (no such target, or not Linux), after the document is kept.
	mount(document)

	got, kept, err := held.document()
	if err != nil || !kept || !bytes.Equal(got, document) {
		t.Fatalf("after a mount was asked, the kept document is %d bytes, kept %v (%v); want the one handed",
			len(got), kept, err)
	}

	// A DIRECTORY IT CANNOT KEEP IN refuses the home before any mount.
	blocked := heldHome{dir: filepath.Join(t.TempDir(), "file"), uid: uint32(os.Getuid())}
	if err := os.WriteFile(blocked.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	answer := mountHome(agentguest.HomeOwner{UID: 1001, GID: 1001}, blocked, slog.New(slog.DiscardHandler))(document)
	if answer.Outcome != guestsecrets.HomeRefused || answer.Reason != guestsecrets.HomeReasonMount {
		t.Fatalf("a home whose document could not be kept answered %+v, want refused", answer)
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

	// REFUSED BY ITS GUARD, before anything is asked of the kernel: the unmount itself would
	// fail here too, on a home that is not there, so the guard's own words are asserted.
	w.held = heldHome{dir: open, uid: uid}
	if err := w.UnmountHome(t.Context()); err == nil || !strings.Contains(err.Error(), "kept document") {
		t.Fatalf("an unmount whose kept document cannot be trusted answered %v, want refused by its guard", err)
	}
}
