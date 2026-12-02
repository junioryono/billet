//go:build linux

package guestclone

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames from under fromDir to to under toDir, refusing a name toDir
// already holds rather than replacing it.
func renameNoReplace(fromDir int, from string, toDir int, to string) error {
	return unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_NOREPLACE)
}

// syncFilesystem writes back everything of the filesystem dir is on: the checkout's
// files and both directories its renames changed.
func syncFilesystem(dir int) error { return unix.Syncfs(dir) }

// devOf is the filesystem st is on.
func devOf(st *unix.Stat_t) uint64 { return st.Dev }

// openUnder opens name under dir as a directory for removal, following no link and
// crossing no mount, a bind mount of the same filesystem included, which a comparison of
// device numbers cannot tell from a directory: a removal never reaches beyond its tree.
func openUnder(dir int, name string) (int, error) {
	how := unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	}

	for {
		fd, err := unix.Openat2(dir, name, &how)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		return fd, err
	}
}

// typeOf is the file type st names.
func typeOf(st *unix.Stat_t) uint32 { return st.Mode & unix.S_IFMT }

// ReleaseView unmounts the view mounted at dir, if one is: a directory that is no mount
// point is nothing to let go of.
func ReleaseView(dir string) error {
	err := unix.Unmount(dir, 0)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}

	return err
}

// permOf is st's permission and special bits.
func permOf(st *unix.Stat_t) uint32 { return st.Mode & 0o7777 }
