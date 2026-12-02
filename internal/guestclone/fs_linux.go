//go:build linux

package guestclone

import "golang.org/x/sys/unix"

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
