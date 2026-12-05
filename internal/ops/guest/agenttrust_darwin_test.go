package guest

import (
	"os"
	"syscall"
	"testing"
)

// bumpChanged moves fi's inode change time on by a nanosecond, alone, in the stat it holds.
func bumpChanged(t *testing.T, fi os.FileInfo) {
	t.Helper()

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("a stat's Sys is %T, not a *syscall.Stat_t", fi.Sys())
	}

	st.Ctimespec.Nsec++
}
