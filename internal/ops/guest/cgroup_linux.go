//go:build linux

package guest

import (
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// errNotCgroup2 is a cgroup path whose object the kernel says is not on cgroup2.
var errNotCgroup2 = errors.New("not on cgroup2")

// isCgroup2 says dir is a directory on the kernel's cgroup2 filesystem, by the magic of the
// filesystem of the very directory opened, its last component not followed: a directory of
// any other kind holding a file of the right name proves nothing.
func isCgroup2(dir string) (bool, error) {
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", dir, err)
	}
	defer unix.Close(fd)

	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return false, fmt.Errorf("ask what holds %s: %w", dir, err)
	}

	return st.Type == unix.CGROUP2_SUPER_MAGIC, nil
}

// readCgroupEvents is the cgroup.events of the cgroup unit, at most limit bytes and one more:
// opened for its identity alone (no link followed, nothing waited on, no device opened),
// held to a regular file on cgroup2 by that descriptor, and only then read through it. An
// absent file is iofs.ErrNotExist; a file on any other filesystem is errNotCgroup2.
func readCgroupEvents(unit string, limit int) ([]byte, error) {
	path := filepath.Join(unit, "cgroup.events")

	id, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, iofs.ErrNotExist
	}

	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(id)

	var fs unix.Statfs_t
	if err := unix.Fstatfs(id, &fs); err != nil {
		return nil, fmt.Errorf("ask what holds %s: %w", path, err)
	}

	if fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, fmt.Errorf("%s: %w", path, errNotCgroup2)
	}

	var st unix.Stat_t
	if err := unix.Fstat(id, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}

	// THE INODE ALREADY HELD, reopened for reading: no name is resolved a second time.
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(id), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("reopen %s: %w", path, err)
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	return io.ReadAll(io.LimitReader(f, int64(limit)+1))
}
