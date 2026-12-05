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

// copyChanged gives to's stat the inode change time from's holds.
func copyChanged(t *testing.T, to, from os.FileInfo) {
	t.Helper()

	dst, dok := to.Sys().(*syscall.Stat_t)
	src, sok := from.Sys().(*syscall.Stat_t)

	if !dok || !sok {
		t.Fatalf("a stat's Sys is %T and %T, not *syscall.Stat_t", to.Sys(), from.Sys())
	}

	dst.Ctimespec = src.Ctimespec
}
