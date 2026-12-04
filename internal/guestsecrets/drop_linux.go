//go:build linux

package guestsecrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Drop overwrites and removes everything the store holds, then unmounts its ramfs (#518):
// a golden build's, once its clone has read its token and its receiver has stopped, so no
// file of the token's is left for a capture and every fork's receiver mounts a ramfs of its
// own. The token's bytes may outlive it in memory the guest freed (the receiver's, git's,
// the kernel's buffers), which is why a build's capture waits for every token to be proved
// revoked or expired, never for this. Nothing serves the store while it is dropped: its
// receiver is stopped first. An error is something that may remain.
func (s *Store) Drop() error {
	info, err := os.Lstat(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("guestsecrets: read the store to drop: %w", err)
	}

	if !info.IsDir() {
		return errors.New("guestsecrets: the store to drop is not a directory")
	}

	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return fmt.Errorf("guestsecrets: read the store to drop: %w", err)
	}

	var errs []error

	for _, e := range entries {
		errs = append(errs, dropEntry(s.Root, e))
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("guestsecrets: drop the store: %w", err)
	}

	if !s.Ramfs {
		return nil
	}

	mounted, err := isRamfs(s.Root)
	if err != nil || !mounted {
		return err
	}

	if err := unix.Unmount(s.Root, 0); err != nil {
		return fmt.Errorf("guestsecrets: unmount the store: %w", err)
	}

	// A FILESYSTEM THAT CANNOT BE READ IS ITS OWN ERROR, never one called unmounted.
	switch mounted, err := isRamfs(s.Root); {
	case err != nil:
		return err
	case mounted:
		return errors.New("guestsecrets: the store is still a ramfs after it was unmounted")
	}

	return nil
}

// dropEntry overwrites and removes one entry of the store's root: a directory whole, a
// regular file once overwritten, and anything else (a link, which is never followed)
// removed as it is.
func dropEntry(root string, e os.DirEntry) error {
	path := filepath.Join(root, e.Name())

	switch {
	case e.IsDir():
		return wipe(path)
	case e.Type().IsRegular():
		r, err := os.OpenRoot(root)
		if err != nil {
			return err
		}

		err = errors.Join(overwrite(r, e.Name()), r.Close())
		if err != nil {
			return err
		}
	}

	return os.Remove(path)
}

// Dropped reports whether the store at root holds nothing and is no ramfs (#518): what a
// golden build's hold asks before it answers held. Only a root that does not exist, or an
// empty directory on another filesystem, is dropped; one that cannot be read is an error,
// never an answer.
func Dropped(root string) (bool, error) {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("guestsecrets: read the store: %w", err)
	}

	if !info.IsDir() {
		return false, errors.New("guestsecrets: the store is not a directory")
	}

	mounted, err := isRamfs(root)
	if err != nil || mounted {
		return false, err
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return false, fmt.Errorf("guestsecrets: read the store: %w", err)
	}

	return len(entries) == 0, nil
}

// PortFree reports whether nothing holds the receiver's port: a bind that succeeds proves
// so, and is let go at once, never listening, so no push is ever accepted into it. Any
// error but EADDRINUSE is could-not-tell.
func PortFree() (bool, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("guestsecrets: open a vsock socket: %w", err)
	}

	defer unix.Close(fd)

	err = unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port})
	if errors.Is(err, unix.EADDRINUSE) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("guestsecrets: bind vsock port %d: %w", Port, err)
	}

	return true, nil
}
