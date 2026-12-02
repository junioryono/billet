//go:build !darwin

package onepassword

import "time"

// epermProvedLater is macOS's alone: on Linux EPERM from a group's kill is a member
// it could not reach, a zombie's group answering success or ESRCH.
const epermProvedLater = false

// killUntilAlone is macOS's alone: Linux delivers a group's kill to a process forked
// as it is delivered, so one kill reaches every member, and the group's end is
// proved after the reap.
func killUntilAlone(int, time.Time) bool { return true }

// ownershipHonoured is macOS's question alone. On Linux a network or FUSE file
// system reports owners another machine or a daemon chose, and is not refused here:
// ADR-043 says so, and the operator names op on a local file system.
func ownershipHonoured(string) bool { return true }
