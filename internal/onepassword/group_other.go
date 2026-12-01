//go:build !darwin

package onepassword

import "time"

// epermProvedLater is macOS's alone: Linux answers a group whose one member is a
// zombie with ESRCH, so EPERM from a group's kill is a member it could not reach.
const epermProvedLater = false

// killUntilAlone is macOS's alone: Linux delivers a group's kill to a process forked
// as it is delivered, so one kill reaches every member, and the group's end is
// proved after the reap.
func killUntilAlone(int, time.Time) bool { return true }

// ownershipHonoured is macOS's question alone: Linux has no mount that ignores the
// owners its files record.
func ownershipHonoured(string) bool { return true }
