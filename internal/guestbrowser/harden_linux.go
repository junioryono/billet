//go:build linux

package guestbrowser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// A BILLET IMAGE KEEPS GITHUB'S MODES, WHICH NO ACCOUNT BUT ROOT'S CHROME MAY RUN UNDER.
// GitHub's template leaves /opt writable by every account, and billet's completer gives
// /opt/google, Chrome's own directory among it, mode 0777 the same way (#584), so on a real
// image the engine's check of Chrome's path refuses every start (measured on ubuntu-01,
// 2026-12-01, #1022). An image keeps that parity, for its jobs; a fork that starts a
// browser takes Chrome's path first, as root, before anything of its owner's runs (the
// agent runs this before it starts the engine): every directory above Chrome's own that
// another account may write gets its sticky bit, so none may replace a name root owns in
// it, and Chrome's own directory and everything in it loses group and other write. All of
// it by descriptor, never by a name resolved twice, and refused for anything root does
// not own. The engine's check of the path, run at every start, is unchanged.

// maxHardened bounds the entries Harden takes in Chrome's directory.
const maxHardened = 1 << 16

// errNotRoots is a name on Chrome's path, or in its directory, that root does not own.
var errNotRoots = errors.New("guestbrowser: a name on Chrome's path is not root's, so it is not taken")

// Harden takes chrome's path for the engine, and answers nil only once the engine's own
// check accepts it.
func Harden(chrome string) error { return harden(chrome, 0) }

// harden is Harden for names owned by owner, root in a guest and the test's own account in
// its tests, as executable's owner is.
func harden(chrome string, owner uint32) error {
	if !filepath.IsAbs(chrome) || filepath.Clean(chrome) != chrome || chrome == "/" {
		return fmt.Errorf("guestbrowser: %s is not an absolute, clean path", chrome)
	}

	dir := filepath.Dir(chrome)

	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("guestbrowser: open /: %w", err)
	}

	// EVERY DIRECTORY ABOVE CHROME'S OWN, from the root down, each opened from the last
	// without following a link: one another account may write is made sticky.
	if err := stickyIfShared(fd, owner); err != nil {
		_ = unix.Close(fd)

		return err
	}

	names := strings.Split(strings.TrimPrefix(dir, "/"), "/")

	for i, name := range names {
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)

		if err != nil {
			return fmt.Errorf("guestbrowser: open %s on Chrome's path: %w", name, err)
		}

		fd = next

		// CHROME'S OWN DIRECTORY IS NOT MADE STICKY: below, it is made root's alone.
		if i == len(names)-1 {
			break
		}

		if err := stickyIfShared(fd, owner); err != nil {
			_ = unix.Close(fd)

			return err
		}
	}

	// CHROME'S OWN DIRECTORY AND EVERYTHING IN IT, its program and its libraries: no
	// account but root may write any of it.
	left := maxHardened
	err = unshare(fd, owner, &left)
	_ = unix.Close(fd)

	if err != nil {
		return err
	}

	ok, err := executable(chrome, owner)

	switch {
	case err != nil:
		return fmt.Errorf("guestbrowser: Chrome's path is still not one the engine runs: %w", err)
	case !ok:
		return ErrChromeAbsent
	}

	return nil
}

// stickyIfShared gives the directory fd its sticky bit when another account may write it,
// refusing one root does not own.
func stickyIfShared(fd int, owner uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("guestbrowser: read a directory on Chrome's path: %w", err)
	}

	if st.Uid != 0 && st.Uid != owner {
		return errNotRoots
	}

	mode := st.Mode & 0o7777
	if mode&0o022 == 0 || mode&unix.S_ISVTX != 0 {
		return nil
	}

	if err := unix.Fchmod(fd, mode|unix.S_ISVTX); err != nil {
		return fmt.Errorf("guestbrowser: make a directory on Chrome's path sticky: %w", err)
	}

	return nil
}

// unshare takes group and other write from the directory fd and everything below it, each
// opened from its directory without following a link; a link is left as it is, since its
// mode is no one's to use. left bounds the entries taken.
func unshare(fd int, owner uint32, left *int) error {
	if err := takeWrite(fd, owner); err != nil {
		return err
	}

	dup, err := unix.Dup(fd)
	if err != nil {
		return fmt.Errorf("guestbrowser: read Chrome's directory: %w", err)
	}

	f := os.NewFile(uintptr(dup), "chrome-directory")
	defer f.Close()

	for {
		entries, err := f.ReadDir(256)

		for _, e := range entries {
			*left--
			if *left < 0 {
				return errors.New("guestbrowser: Chrome's directory holds more than its bound")
			}

			if err := unshareEntry(fd, e.Name(), owner, left); err != nil {
				return err
			}
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("guestbrowser: read Chrome's directory: %w", err)
		}
	}
}

// unshareEntry takes write from one name in the directory fd, by a descriptor of its own,
// and below it when it is a directory.
func unshareEntry(fd int, name string, owner uint32, left *int) error {
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("guestbrowser: read a name in Chrome's directory: %w", err)
	}

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return nil
	case unix.S_IFDIR:
		child, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("guestbrowser: open a directory in Chrome's directory: %w", err)
		}
		defer unix.Close(child)

		return unshare(child, owner, left)
	case unix.S_IFREG:
		// O_NONBLOCK, so a name swapped for a FIFO meanwhile never holds the open.
		file, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("guestbrowser: open a file in Chrome's directory: %w", err)
		}
		defer unix.Close(file)

		return takeWrite(file, owner)
	default:
		return errors.New("guestbrowser: Chrome's directory holds a name that is neither a file, a directory " +
			"nor a link")
	}
}

// takeWrite takes group and other write from what fd holds, refusing one root does not
// own, and one that is neither a file nor a directory once opened.
func takeWrite(fd int, owner uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("guestbrowser: read a name in Chrome's directory: %w", err)
	}

	if st.Uid != 0 && st.Uid != owner {
		return errNotRoots
	}

	if kind := st.Mode & unix.S_IFMT; kind != unix.S_IFREG && kind != unix.S_IFDIR {
		return errors.New("guestbrowser: a name in Chrome's directory is neither a file nor a directory")
	}

	mode := st.Mode & 0o7777
	if mode&0o022 == 0 {
		return nil
	}

	if err := unix.Fchmod(fd, mode&^0o022); err != nil {
		return fmt.Errorf("guestbrowser: take write from a name in Chrome's directory: %w", err)
	}

	return nil
}
