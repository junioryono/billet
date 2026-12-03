//go:build darwin

package guestclone

import "golang.org/x/sys/unix"

// renameNoReplace renames from under fromDir to to under toDir, refusing a name toDir
// already holds rather than replacing it.
func renameNoReplace(fromDir int, from string, toDir int, to string) error {
	return unix.RenameatxNp(fromDir, from, toDir, to, unix.RENAME_EXCL)
}

// syncFilesystem writes back what macOS can for dir, which has no syncfs: the directory
// itself. A clone runs in a Linux guest; this is a test's.
func syncFilesystem(dir int) error { return unix.Fsync(dir) }

// devOf is the filesystem st is on.
func devOf(st *unix.Stat_t) uint64 { return uint64(st.Dev) }

// openUnder opens name under dir as a directory for removal, following no link; macOS
// mounts no bind mounts, and removeTree compares device numbers besides.
func openUnder(dir int, name string) (int, error) { return openDir(dir, name) }

// typeOf is the file type st names.
func typeOf(st *unix.Stat_t) uint32 { return uint32(st.Mode) & unix.S_IFMT }

// ReleaseView is the Linux guest's; on this platform there is no view to let go of.
func ReleaseView(string) error { return nil }

// permOf is st's permission and special bits.
func permOf(st *unix.Stat_t) uint32 { return uint32(st.Mode) & 0o7777 }
