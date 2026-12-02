//go:build linux

package egress

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// netnsKey is this thread's network namespace, by the device and inode of its namespace
// file: what keeps two namespaces' exclusions apart, a test's throwaway one and the host's
// among them. The thread's, not the process's: nft runs in the namespace of the thread
// that starts it.
func netnsKey() (uint64, uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/thread-self/ns/net", &st); err != nil {
		return 0, 0, fmt.Errorf("egress: read this process's network namespace: %w", err)
	}

	return uint64(st.Dev), st.Ino, nil //nolint:unconvert // Dev's width differs by architecture
}

// procLocks is the kernel's table of file locks.
const procLocks = "/proc/locks"

// lockedByAnyone answers whether a process holds a flock on f's file, and which, read
// from the kernel's table of locks, which names each by its device and inode. A table
// that cannot be read is could-not-tell.
func lockedByAnyone(f *os.File) (int, bool, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, false, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false, errors.New("egress: the lock's stat carries no device and inode")
	}

	table, err := os.Open(procLocks)
	if err != nil {
		return 0, false, fmt.Errorf("egress: read the kernel's locks: %w", err)
	}
	defer table.Close()

	return flockHeld(table, uint64(st.Dev), st.Ino) //nolint:unconvert // Dev's width differs by architecture
}

// flockHeld reads /proc/locks for a held flock (not a waiter's) on dev and ino, and the
// pid holding it: each line is `N: FLOCK ADVISORY WRITE <pid> <major>:<minor>:<inode>
// <start> <end>`, the major and minor in hex. A line on the file that cannot be read as
// an exclusive holder's is could-not-tell, never free.
func flockHeld(table io.Reader, dev, ino uint64) (int, bool, error) {
	want := fmt.Sprintf("%02x:%02x:%d", devMajor(dev), devMinor(dev), ino)

	lines := bufio.NewScanner(table)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 6 || fields[1] != "FLOCK" || fields[5] != want {
			continue
		}

		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 || fields[3] != "WRITE" {
			return 0, false, fmt.Errorf("egress: the kernel's lock on the exclusion reads %q, not an exclusive "+
				"holder's", lines.Text())
		}

		return pid, true, nil
	}

	if err := lines.Err(); err != nil {
		return 0, false, fmt.Errorf("egress: read the kernel's locks: %w", err)
	}

	return 0, false, nil
}

// devMajor and devMinor split a Linux device number as the kernel's new encoding does.
func devMajor(dev uint64) uint64 { return ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff) }

func devMinor(dev uint64) uint64 { return (dev & 0xff) | ((dev >> 12) &^ 0xff) }
