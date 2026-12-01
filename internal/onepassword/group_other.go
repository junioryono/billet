//go:build !darwin

package onepassword

// onlyZombieLeader is macOS's alone: elsewhere a group whose one member is a zombie
// answers a kill with ESRCH, so EPERM is never taken for it.
func onlyZombieLeader(int) bool { return false }
