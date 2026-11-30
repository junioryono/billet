package state

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A NODE STATE DIRECTORY HAS ONE HOLDER (#982), named by the sentinel a node's claim
// and its declared unit paths read, and a released lock is free again.
func TestANodeStateDirectoryHasOneHolder(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "node")

	first, err := LockNodeStateDir(dir)
	if err != nil {
		t.Fatalf("the first lock: %v", err)
	}

	if first.Path() != NodeStateLockPath(dir) {
		t.Errorf("the lock is at %s, not %s", first.Path(), NodeStateLockPath(dir))
	}

	if _, err := LockNodeStateDir(dir); !errors.Is(err, ErrNodeStateLocked) || !errors.Is(err, ErrLocked) {
		t.Fatalf("a second holder was answered %v", err)
	}

	if held, err := LockHeld(NodeStateLockPath(dir)); err != nil || !held {
		t.Fatalf("LockHeld beside a holder: %v %v", held, err)
	}

	if err := first.Release(); err != nil {
		t.Fatal(err)
	}

	again, err := LockNodeStateDir(dir)
	if err != nil {
		t.Fatalf("a released lock could not be taken again: %v", err)
	}

	if err := again.Release(); err != nil {
		t.Fatal(err)
	}
}

// NOT THE CONTROL PLANE'S LOCK: a host may give both roles one directory, and the
// node must not be refused by the server beside it.
func TestTheNodeStateLockIsNotTheControlPlanesLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	plane, err := LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := plane.Release(); err != nil {
			t.Error(err)
		}
	})

	node, err := LockNodeStateDir(dir)
	if err != nil {
		t.Fatalf("a node sharing the control plane's directory was refused: %v", err)
	}

	if err := node.Release(); err != nil {
		t.Fatal(err)
	}
}

// RUN AS ROOT, THE LOCK FILE IS HANDED TO ITS DIRECTORY'S OWNER: `billet node ending
// acknowledge` takes it as root, and a root-owned 0600 file would refuse the node
// service's next open, so the node would never start again. Only root can stage it.
func TestARootCreatedNodeStateLockIsHandedToItsDirectorysOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root creates a lock file another account owns")
	}

	dir := filepath.Join(t.TempDir(), "node")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	const nobody = 65534
	if err := os.Chown(dir, nobody, nobody); err != nil {
		t.Fatal(err)
	}

	lock, err := LockNodeStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})

	info, err := os.Stat(NodeStateLockPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != nobody || st.Gid != nobody {
		t.Fatalf("the lock file root created is owned %d:%d, not by its directory's owner", st.Uid, st.Gid)
	}
}

// A ROOT FILE LINKED IN AS THE LOCK IS NOT HANDED OVER, with its second name or without:
// the directory's owner could link any of root's files there as node.lock and remove the
// link once root has it open, and only a file this call created is handed back. Only root
// can stage it.
func TestARootFileLinkedInAsTheLockIsNotHandedOver(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root owns a file another account's directory can link")
	}

	base := t.TempDir()
	dir := filepath.Join(base, "node")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	const nobody = 65534
	if err := os.Chown(dir, nobody, nobody); err != nil {
		t.Fatal(err)
	}

	roots := filepath.Join(base, "roots")
	if err := os.WriteFile(roots, []byte("root's own\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(roots, NodeStateLockPath(dir)); err != nil {
		t.Fatal(err)
	}

	// THE LOCK IS TAKEN ON WHAT IS THERE, and the file is handed to nobody: it was not made
	// by this call, so nothing says it is a lock, however its names are moved about.
	lock, err := LockNodeStateDir(dir)
	if err != nil {
		t.Fatalf("an existing file at the lock's name refused the lock: %v", err)
	}

	if err := lock.Release(); err != nil {
		t.Error(err)
	}

	// AND NOT IF IT HAS ONE NAME LEFT, the interleaving where the planted link is removed
	// after the open: the original's link count is 1 again.
	if err := os.Remove(roots); err != nil {
		t.Fatal(err)
	}

	lock, err = LockNodeStateDir(dir)
	if err != nil {
		t.Fatalf("lock again: %v", err)
	}

	if err := lock.Release(); err != nil {
		t.Error(err)
	}

	info, err := os.Stat(NodeStateLockPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
		t.Errorf("root's file was handed to %d", st.Uid)
	}
}

// A LOCK FILE ITS CREATOR LOSES TO ANOTHER ROOT CALLER IS STILL HANDED BACK: the creator
// hands it back before it locks it, since the caller that wins the lock opened a file it did
// not make and hands nothing back. Only root can stage it.
func TestALockFileItsCreatorLosesIsStillHandedBack(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root's lock file is handed back")
	}

	dir := filepath.Join(t.TempDir(), "node")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	const nobody = 65534
	if err := os.Chown(dir, nobody, nobody); err != nil {
		t.Fatal(err)
	}

	// THE OTHER CALLER TAKES THE LOCK between the creator's open and its lock.
	var other *NodeStateLock

	nodeStateOpened = func() {
		nodeStateOpened = func() {}

		lock, err := LockNodeStateDir(dir)
		if err != nil {
			t.Errorf("the other caller: %v", err)

			return
		}

		other = lock
	}
	t.Cleanup(func() { nodeStateOpened = func() {} })

	if lock, err := LockNodeStateDir(dir); !errors.Is(err, ErrNodeStateLocked) {
		if lock != nil {
			if rerr := lock.Release(); rerr != nil {
				t.Error(rerr)
			}
		}

		t.Fatalf("the creator took a lock the other caller held: %v", err)
	}

	if other == nil {
		t.Fatal("the other caller took no lock")
	}

	if err := other.Release(); err != nil {
		t.Error(err)
	}

	info, err := os.Stat(NodeStateLockPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != nobody {
		t.Errorf("the lock file is %d's, want the directory owner's", st.Uid)
	}
}

// THE HAND-BACK CHANGES NOTHING WHERE THE OWNERS ALREADY AGREE, so a root node whose
// directory is root's own is not refused by it. The seam stands in for root.
func TestTheHandBackLeavesAnAgreeingOwnerAlone(t *testing.T) {
	nodeStateEUID = func() int { return 0 }
	t.Cleanup(func() { nodeStateEUID = os.Geteuid })

	lock, err := LockNodeStateDir(filepath.Join(t.TempDir(), "node"))
	if err != nil {
		t.Fatalf("an agreeing owner refused the lock: %v", err)
	}

	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
}
