//go:build !linux

package agentguest

// PersistHome refuses: a home is mounted, and its directories linked, only in a Linux
// guest.
func PersistHome(string, string, []string) ([]PersistOutcome, error) { return nil, errNotLinux }
