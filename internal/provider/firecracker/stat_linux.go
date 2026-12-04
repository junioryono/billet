//go:build linux

package firecracker

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// identityOf is what makes a file the same file across two reads of it.
func identityOf(path string, st *unix.Stat_t) fileIdentity {
	return fileIdentity{
		path: path, dev: st.Dev, ino: st.Ino, size: st.Size,
		mtimeNsec: unix.TimespecToNsec(st.Mtim), ctimeNsec: unix.TimespecToNsec(st.Ctim),
	}
}

// mountIDOf is the id of the mount path is on, as mountinfo's first field names it.
func mountIDOf(path string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st); err != nil {
		return 0, fmt.Errorf("statx %s: %w", path, err)
	}

	if st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, fmt.Errorf("statx %s gave no mount id", path)
	}

	return st.Mnt_id, nil
}

// kernelRelease is the running kernel's release (uname -r).
func kernelRelease() (string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", err
	}

	return unix.ByteSliceToString(u.Release[:]), nil
}

// renameNoReplace renames within held directories, refusing a target that exists.
func renameNoReplace(fromDir int, from string, toDir int, to string) error {
	return unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_NOREPLACE)
}
