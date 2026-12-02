package onepassword

import (
	"syscall"
	"time"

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
