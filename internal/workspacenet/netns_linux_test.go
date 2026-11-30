//go:build linux

package workspacenet

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A CLOSE DURING A CALL ON THE DESCRIPTOR DOES NOT GIVE ITS NUMBER AWAY: the next open in
// the process takes another, and the descriptor is the namespace until the call returns,
// so a setns made with it never enters whatever an open elsewhere took. After the call,
// nothing more is done with the handle. Needs no privilege: a handle on this process's own
// namespace, opened as Open opens another's.
func TestAClosedNamespacesNumberIsNotGivenAwayMidCall(t *testing.T) {
	t.Parallel()

	f, err := os.Open("/proc/self/ns/net")
	if err != nil {
		t.Fatalf("open this process's network namespace: %v", err)
	}

	n := &Namespace{file: f}

	before, err := n.Inode()
	if err != nil {
		t.Fatalf("Inode: %v", err)
	}

	var (
		taken  bool
		during uint64
	)

	if err := n.withFD(func(fd int) error {
		closed := make(chan error, 1)

		go func() { closed <- n.Close() }()

		if err := <-closed; err != nil {
			return err
		}

		other, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}
		defer other.Close()

		taken = int(other.Fd()) == fd

		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}

		during = st.Ino

		return nil
	}); err != nil {
		t.Fatalf("withFD: %v", err)
	}

	if taken {
		t.Error("an open during the call took the namespace's descriptor number")
	}

	if during != before {
		t.Errorf("the descriptor named inode %d during the call, want the namespace's %d", during, before)
	}

	if _, err := n.Inode(); err == nil || !strings.Contains(err.Error(), "closed file") {
		t.Errorf("Inode after Close = %v, want the handle closed", err)
	}
}
