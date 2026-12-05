//go:build darwin

package guest

import (
	iofs "io/fs"
	"syscall"
)

// changedAt is when fi's inode last changed (its ctime), in nanoseconds, which every utimes and
// every mkdir sets whatever time they set; false when fi says nothing of it.
func changedAt(fi iofs.FileInfo) (int64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}

	return st.Ctimespec.Nano(), true
}
