//go:build !darwin

package onepassword

import "time"

// onlyZombieLeader is macOS's alone: elsewhere a group whose one member is a zombie
// answers a kill with ESRCH, so EPERM is never taken for it.
func onlyZombieLeader(int) bool { return false }

// killUntilAlone is macOS's alone: Linux delivers a group's kill to a process forked
// as it is delivered, so one kill reaches every member, and the group's end is
// proved after the reap.
func killUntilAlone(int, time.Time) bool { return true }
