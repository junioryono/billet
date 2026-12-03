//go:build !linux

package firecracker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// identityOf is what makes a file the same file across two reads of it.
func identityOf(path string, st *unix.Stat_t) fileIdentity {
	return fileIdentity{
		path: path, dev: uint64(st.Dev), ino: st.Ino, size: st.Size,
		mtimeNsec: unix.TimespecToNsec(st.Mtim), ctimeNsec: unix.TimespecToNsec(st.Ctim),
	}
}

// mountIDOf is the id of the mount path is on, which only Linux names.
func mountIDOf(string) (uint64, error) {
	return 0, errors.ErrUnsupported
}

// kernelRelease is the running kernel's release, which only a Linux kernel billet runs
// microVMs on has.
func kernelRelease() (string, error) {
	return "", errors.ErrUnsupported
}

// renameNoReplace renames within held directories, refusing a target that exists.
func renameNoReplace(fromDir int, from string, toDir int, to string) error {
	return unix.RenameatxNp(fromDir, from, toDir, to, unix.RENAME_EXCL)
}
