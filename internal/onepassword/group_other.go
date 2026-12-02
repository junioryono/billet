//go:build !darwin

package onepassword

import (
	"time"

	"golang.org/x/sys/unix"
)

// epermProvedLater is macOS's alone: on Linux EPERM from a group's kill is a member
// it could not reach, a zombie's group answering success or ESRCH.
const epermProvedLater = false

// killUntilAlone is macOS's alone: Linux delivers a group's kill to a process forked
// as it is delivered, so one kill reaches every member, and the group's end is
// proved after the reap.
func killUntilAlone(int, time.Time) bool { return true }

// remoteFilesystems are the file systems whose owners and contents another machine or
// a daemon in user space reports (linux/magic.h): NFS, SMB and CIFS, FUSE, 9P, Ceph,
// AFS and Coda. op's path is refused on any of them, since an owner they report proves
// nothing about who may replace the file.
var remoteFilesystems = map[int64]bool{
	0x6969: true, 0xfe534d42: true, 0xff534d42: true, 0x517b: true, 0x65735546: true, 0x01021997: true,
	0x00c36400: true, 0x5346414f: true, 0x73757245: true,
}

// ownershipHonoured reports whether path is on a file system whose owners the kernel
// keeps itself, refusing one whose owners another machine or a daemon reports, and one
// it cannot read.
func ownershipHonoured(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}

	return !remoteFilesystems[int64(st.Type)] //nolint:unconvert,nolintlint // Statfs_t.Type is int32 on 32-bit
}

// noAllowingACL is macOS's question alone. On Linux a POSIX ACL that grants a named
// user or group anything shows its mask in the mode's group bits (POSIX.1e), so an
// entry granting another user write leaves the group write bit set, which the mode
// check refuses.
func noAllowingACL(string) bool { return true }
