//go:build unix

package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// ErrNodeStateLocked means another node process holds this node state directory.
var ErrNodeStateLocked = errors.New("state: another billet node is running on this node state directory")

// nodeStateLockFile is the node's lock inside node.state_dir. NOT billet.lock, which is
// the control plane's own lock on its directory: a host running both roles may give
// them one directory, and the two roles must not exclude each other.
const nodeStateLockFile = "node.lock"

// NodeStateLockPath is where LockNodeStateDir puts its lock: the one spelling the node,
// its declared unit paths and the acceptance check that it stopped all name.
func NodeStateLockPath(stateDir string) string {
	return filepath.Join(stateDir, nodeStateLockFile)
}

// NodeStateLock is an exclusive lock on a node state directory, held for the node
// process's life (#982).
//
// THE DEPLOYMENT LOCK IS NOT ENOUGH ON ITS OWN. Its directory follows server.lock_dir
// or, unset, the per-user default, which follows HOME or XDG_STATE_HOME: two node
// processes started on one state directory with different environments each take a
// deployment lock of their own and both run, managing the same compute under the same
// identity, where either can adopt, sweep or destroy the other's live work. This lock
// is in the state directory itself, so any two processes sharing it collide whatever
// their environment. It is taken whatever node.allow_unlocked_deployment says: that
// setting is about a host with nowhere to put the deployment lock, and a node writes
// its state directory regardless.
type NodeStateLock struct {
	inner *dirLock
	path  string
}

// LockNodeStateDir takes the node state directory's lock, creating the directory if
// it does not exist. Contention is ErrNodeStateLocked, never a lock that is not one.
//
// RUN AS ROOT, a lock file this call created is handed to the directory's owner by its
// descriptor. `billet node ending acknowledge` runs as root under this lock, and a file it
// created root-owned and 0600 would refuse the node service's next open, which would then
// never start. A file that was already there is never handed over, whoever owns it: the
// directory's owner could have put any of root's files there under the lock's name, and
// moved names about between any check and the change, so only an inode this call made
// itself is one it knows to be a lock.
func LockNodeStateDir(stateDir string) (*NodeStateLock, error) {
	if stateDir == "" {
		return nil, errors.New("state: a node state lock needs a directory")
	}

	stateDir = filepath.Clean(stateDir)

	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("state: create the node state directory %s: %w", stateDir, err)
	}

	path := NodeStateLockPath(stateDir)

	// HANDED BACK BEFORE IT IS LOCKED: a creator that then loses the lock to another root
	// caller, which opened the file it made, would otherwise leave it root's for good, since
	// neither would hand it back.
	inner, err := lockNewOrExisting(path, func(f *os.File) error {
		if nodeStateEUID() != 0 {
			return nil
		}

		if err := giveToDirectoryOwner(f, stateDir); err != nil {
			return fmt.Errorf("state: hand %s to its directory's owner: %w", path, err)
		}

		return nil
	})
	if err != nil {
		if errors.Is(err, ErrLocked) {
			// BOTH SENTINELS: ErrLocked is what every lock on a state directory answers, and
			// ErrNodeStateLocked says which one.
			return nil, fmt.Errorf("%w (%w). Two node processes on one state directory manage the same "+
				"compute whatever lock directory each was given; stop the other before starting this one",
				ErrNodeStateLocked, err)
		}

		return nil, fmt.Errorf("state: lock the node state directory: %w", err)
	}

	return &NodeStateLock{inner: inner, path: path}, nil
}

// nodeStateEUID is the effective uid the hand-back asks about, a seam for a test that
// cannot run as root. nodeStateOpened runs between the lock file's open and its lock, a
// seam for a test that stages another caller taking the lock between the two.
var (
	nodeStateEUID   = os.Geteuid
	nodeStateOpened = func() {}
)

// lockNewOrExisting opens and locks the lock file: first exclusively, and only if it is
// there already as it is, never following a link at the name. A file this call created is
// given to made before it is locked, whoever then wins the lock. A file removed between the
// two opens is created again.
func lockNewOrExisting(path string, made func(*os.File) error) (*dirLock, error) {
	for range 3 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)

		switch {
		case err == nil:
			if merr := made(f); merr != nil {
				return nil, errors.Join(merr, f.Close())
			}
		case errors.Is(err, fs.ErrExist):
			f, err = os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}

		if err != nil {
			return nil, fmt.Errorf("open lock file %s: %w", path, err)
		}

		nodeStateOpened()

		return flockOwned(f, path, false, fileGroup{})
	}

	return nil, fmt.Errorf("open lock file %s: it was removed each time it was opened", path)
}

// giveToDirectoryOwner chowns the lock file this call created to the owner of the
// directory it is in, by its descriptor: a regular file root owns with no other name. A
// file somebody else owns is theirs already and is left alone; one with a second name
// somebody linked to it since it was made is refused rather than given away.
func giveToDirectoryOwner(f *os.File, dir string) error {
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return err
	}

	fileInfo, err := f.Stat()
	if err != nil {
		return err
	}

	want, ok1 := dirInfo.Sys().(*syscall.Stat_t)
	got, ok2 := fileInfo.Sys().(*syscall.Stat_t)

	switch {
	case !ok1 || !ok2:
		return errors.New("the platform did not report the owners")
	case got.Uid != 0 || got.Uid == want.Uid && got.Gid == want.Gid:
		return nil
	case !fileInfo.Mode().IsRegular():
		return fmt.Errorf("it is not a regular file (%s)", fileInfo.Mode().Type())
	case got.Nlink != 1:
		return fmt.Errorf("root owns it under %d names, so it is not one this lock made", got.Nlink)
	}

	return f.Chown(int(want.Uid), int(want.Gid))
}

// Path is where the lock is.
func (l *NodeStateLock) Path() string {
	if l == nil {
		return ""
	}

	return l.path
}

// Release drops the lock. Safe on nil.
func (l *NodeStateLock) Release() error {
	if l == nil {
		return nil
	}

	return l.inner.release()
}
