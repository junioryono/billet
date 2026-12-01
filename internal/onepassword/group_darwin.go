package onepassword

import "golang.org/x/sys/unix"

// szomb is a process that has exited and not been reaped (macOS's sys/proc.h).
const szomb = 5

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
