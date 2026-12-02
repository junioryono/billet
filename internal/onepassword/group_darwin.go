package onepassword

import (
	"encoding/binary"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// szomb is a process that has exited and not been reaped (macOS's sys/proc.h).
const szomb = 5

// epermProvedLater is that macOS's EPERM from a group's kill is judged by the
// process table and the group's end, which the read asks after it.
const epermProvedLater = true

// onlyZombieLeader reports whether group pgid holds its leader alone, exited and
// unreaped: the group macOS answers a kill with EPERM though nothing in it can be
// signalled. A listing that cannot be read says no.
func onlyZombieLeader(pgid int) bool {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil || len(procs) != 1 {
		return false
	}

	p := procs[0].Proc

	return int(p.P_pid) == pgid && p.P_stat == szomb
}

// killUntilAlone kills group pgid again until it holds its leader alone, exited and
// unreaped, at most until deadline. On macOS a group's kill can miss a process
// forked as it is delivered: a sleep a killed shell had just started was left
// running in the group, its parent launchd (2026-12-01, macOS 27, under -race). The
// leader, unreaped, keeps the group's id its own, so killing it again reaches no
// other group.
func killUntilAlone(pgid int, deadline time.Time) bool {
	for !onlyZombieLeader(pgid) {
		if time.Now().After(deadline) {
			return false
		}

		// THE LISTING DECIDES, not the kill's answer, which is EPERM for the leader
		// alone and success for any one member reached.
		_ = syscall.Kill(-pgid, syscall.SIGKILL) //nolint:errcheck // the listing above, asked again, is the answer.

		time.Sleep(10 * time.Millisecond)
	}

	return true
}

// ownershipHonoured reports whether the volume path is on is local and keeps the
// owners its files record: macOS can mount a volume ignoring them
// (MNT_IGNORE_OWNERSHIP, as it does external drives), where every file reads as the
// viewer's own, and a network or FUSE volume (no MNT_LOCAL) reports owners another
// machine or a daemon chose. A volume that cannot be asked says no.
func ownershipHonoured(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}

	return st.Flags&unix.MNT_IGNORE_OWNERSHIP == 0 && st.Flags&unix.MNT_LOCAL != 0
}

// noAllowingACL reports whether path carries no ACL entry that allows anything. The
// mode bits say nothing of an ACL, which can grant another user the right to write,
// delete or take a file, so any allowing entry is refused, whoever it names and
// whatever it grants: billet resolves no principal. An entry that only denies narrows
// what the mode allows (a home directory's "everyone deny delete"), and is accepted.
// An ACL that cannot be read is refused.
//
// Read with getattrlist's ATTR_CMN_EXTENDED_SECURITY, which answers a kauth_filesec,
// measured on macOS 27.2 on 2026-12-01: no ACL is an empty reference; an ACL is its
// magic (0x012cc16d), its owner's and group's GUIDs, then its count and flags and an
// entry of 24 bytes each, its kind in the low four bits of its flags (1 allow, 2 deny).
func noAllowingACL(path string) bool {
	al := attrList{bitmapCount: unix.ATTR_BIT_MAP_COUNT, common: unix.ATTR_CMN_EXTENDED_SECURITY}
	buf := make([]byte, aclBuffer)

	p, err := unix.BytePtrFromString(path)
	if err != nil {
		return false
	}

	//nolint:staticcheck // x/sys has no libSystem wrapper for getattrlist, and cgo would end the static binary.
	if _, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&al)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), fsoptNoFollow, 0); errno != 0 {
		return false
	}

	return aclAllowsNothing(buf)
}

// aclAllowsNothing judges getattrlist's answer for ATTR_CMN_EXTENDED_SECURITY alone,
// refusing anything that does not bounds-check.
func aclAllowsNothing(buf []byte) bool {
	const ref = 4 // the answer's length, then the attribute's reference

	if len(buf) < ref+8 {
		return false
	}

	total := binary.LittleEndian.Uint32(buf)
	off := int64(int32(binary.LittleEndian.Uint32(buf[ref:])))
	n := int64(binary.LittleEndian.Uint32(buf[ref+4:]))

	if total > uint32(len(buf)) {
		return false
	}

	if n == 0 {
		return true
	}

	start, end := int64(ref)+off, int64(ref)+off+n
	if off < 0 || end > int64(total) || n < aclEntries {
		return false
	}

	sec := buf[start:end]
	if binary.LittleEndian.Uint32(sec) != filesecMagic {
		return false
	}

	count := binary.LittleEndian.Uint32(sec[aclEntries-8:])
	if count == noACL {
		return true
	}

	if int64(count) > (n-aclEntries)/aceSize {
		return false
	}

	for i := range int64(count) {
		flags := binary.LittleEndian.Uint32(sec[aclEntries+i*aceSize+16:])
		if flags&aceKindMask != aceDeny {
			return false
		}
	}

	return true
}

// attrList is sys/attr.h's struct attrlist.
type attrList struct {
	bitmapCount uint16
	_           uint16
	common      uint32
	volume      uint32
	dir         uint32
	file        uint32
	fork        uint32
}

const (
	// fsoptNoFollow asks of a link itself (sys/attr.h).
	fsoptNoFollow = 0x1
	// aclBuffer holds the largest ACL macOS keeps, 128 entries (KAUTH_ACL_MAX_ENTRIES).
	aclBuffer = 8 << 10
	// filesecMagic is a kauth_filesec's magic (sys/kauth.h).
	filesecMagic = 0x012cc16d
	// aclEntries is where a kauth_filesec's entries begin: its magic, two GUIDs, then
	// the ACL's count and flags.
	aclEntries = 4 + 16 + 16 + 4 + 4
	// aceSize is one kauth_ace: a GUID, its flags and its rights.
	aceSize = 16 + 4 + 4
	// noACL is a filesec that carries no ACL (KAUTH_FILESEC_NOACL).
	noACL = 0xffffffff
	// aceKindMask and aceDeny are an entry's kind (KAUTH_ACE_KINDMASK, KAUTH_ACE_DENY).
	aceKindMask = 0xf
	aceDeny     = 2
)
