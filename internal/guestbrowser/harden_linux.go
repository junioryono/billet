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
	var top unix.Stat_t
	if err := unix.Fstat(fd, &top); err != nil {
		_ = unix.Close(fd)

		return fmt.Errorf("guestbrowser: read Chrome's directory: %w", err)
	}

	w := &unsharing{owner: owner, dev: top.Dev, left: maxHardened}
	err = w.unshare(fd, ".")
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

// unsharing is one walk of Chrome's directory: whose names it takes, the filesystem it
// stays on, and how many more entries it takes.
type unsharing struct {
	owner uint32
	dev   uint64
	left  int
}

// unshare takes group and other write from the directory fd, at rel below Chrome's
// directory, and everything below it, each opened from its directory without following a
// link.
func (w *unsharing) unshare(fd int, rel string) error {
	if err := takeWrite(fd, w.owner); err != nil {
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
			w.left--
			if w.left < 0 {
				return errors.New("guestbrowser: Chrome's directory holds more than its bound")
			}

			if err := w.entry(fd, rel, e.Name()); err != nil {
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

// entry takes write from one name in the directory fd, at rel, by a descriptor of its own,
// and below it when it is a directory.
//
// A LINK IS ROOT'S AND LEADS INSIDE CHROME'S DIRECTORY, or the walk refuses it: Chrome loads
// what its directory holds through any link there, and one leading out of it would leave
// what it leads to as writable as it was. Its own mode is no one's to use, and what it
// leads to inside is taken as its own name. NOR DOES THE WALK LEAVE THE DIRECTORY'S
// FILESYSTEM: a mount below it is not Chrome's to take.
func (w *unsharing) entry(fd int, rel, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("guestbrowser: read a name in Chrome's directory: %w", err)
	}

	if st.Dev != w.dev {
		return errors.New("guestbrowser: Chrome's directory holds another filesystem's mount")
	}

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return w.link(fd, rel, name, st)
	case unix.S_IFDIR:
		child, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("guestbrowser: open a directory in Chrome's directory: %w", err)
		}
		defer unix.Close(child)

		return w.unshare(child, filepath.Join(rel, name))
	case unix.S_IFREG:
		// A FILE WITH A SECOND NAME IS REFUSED, never taken: any account may have linked a
		// file of root's into a directory every account may write, and its other name is
		// not Chrome's to change.
		if st.Nlink != 1 {
			return errors.New("guestbrowser: a file in Chrome's directory has another name")
		}

		// O_NONBLOCK, so a name swapped for a FIFO meanwhile never holds the open.
		file, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("guestbrowser: open a file in Chrome's directory: %w", err)
		}
		defer unix.Close(file)

		return takeWrite(file, w.owner)
	default:
		return errors.New("guestbrowser: Chrome's directory holds a name that is neither a file, a directory " +
			"nor a link")
	}
}

// maxLink bounds a link's target the walk reads.
const maxLink = 4096

// link admits a link at rel/name in the directory fd only when root owns it and its target,
// read once, is relative and stays inside Chrome's directory.
func (w *unsharing) link(fd int, rel, name string, st unix.Stat_t) error {
	if st.Uid != 0 && st.Uid != w.owner {
		return errNotRoots
	}

	buf := make([]byte, maxLink)

	n, err := unix.Readlinkat(fd, name, buf)
	if err != nil {
		return fmt.Errorf("guestbrowser: read a link in Chrome's directory: %w", err)
	}

	if n >= len(buf) {
		return errors.New("guestbrowser: a link in Chrome's directory is longer than its bound")
	}

	target := string(buf[:n])
	if filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(rel, target)) {
		return errors.New("guestbrowser: a link in Chrome's directory leads out of it")
	}

	return nil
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

	kind := st.Mode & unix.S_IFMT
	if kind != unix.S_IFREG && kind != unix.S_IFDIR {
		return errors.New("guestbrowser: a name in Chrome's directory is neither a file nor a directory")
	}

	// THE FILE OPENED HAS ONE NAME, read again from its descriptor: a name swapped since
	// it was read is judged as what was opened.
	if kind == unix.S_IFREG && st.Nlink != 1 {
		return errors.New("guestbrowser: a file in Chrome's directory has another name")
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
