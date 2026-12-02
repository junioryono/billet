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

// netnsKey is this process's network namespace, by the device and inode of its
// namespace file: what keeps two namespaces' exclusions apart, a test's throwaway one
// and the host's among them.
func netnsKey() (uint64, uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/self/ns/net", &st); err != nil {
		return 0, 0, fmt.Errorf("egress: read this process's network namespace: %w", err)
	}

	return uint64(st.Dev), st.Ino, nil //nolint:unconvert // Dev's width differs by architecture
}

// procLocks is the kernel's table of file locks.
const procLocks = "/proc/locks"

// lockedByAnyone answers whether any process holds a flock on f's file, read from the
// kernel's table of locks, which names each by its device and inode. A table that
// cannot be read is could-not-tell.
func lockedByAnyone(f *os.File) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("egress: the lock's stat carries no device and inode")
	}

	table, err := os.Open(procLocks)
	if err != nil {
		return false, fmt.Errorf("egress: read the kernel's locks: %w", err)
	}
	defer table.Close()

	return flockHeld(table, uint64(st.Dev), st.Ino) //nolint:unconvert // Dev's width differs by architecture
}

// flockHeld reads /proc/locks for a held flock (not a waiter's) on dev and ino: each
// line is `N: FLOCK ADVISORY WRITE <pid> <major>:<minor>:<inode> <start> <end>`, the
// major and minor in hex.
func flockHeld(table io.Reader, dev, ino uint64) (bool, error) {
	want := fmt.Sprintf("%02x:%02x:%d", devMajor(dev), devMinor(dev), ino)

	lines := bufio.NewScanner(table)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 6 || fields[1] != "FLOCK" {
			continue
		}

		if _, err := strconv.Atoi(fields[4]); err != nil {
			continue
		}

		if fields[5] == want {
			return true, nil
		}
	}

	if err := lines.Err(); err != nil {
		return false, fmt.Errorf("egress: read the kernel's locks: %w", err)
	}

	return false, nil
}

// devMajor and devMinor split a Linux device number as the kernel's new encoding does.
func devMajor(dev uint64) uint64 { return ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff) }

func devMinor(dev uint64) uint64 { return (dev & 0xff) | ((dev >> 12) &^ 0xff) }
