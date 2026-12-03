//go:build linux

package guest

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// isCgroup2 says dir is on the kernel's cgroup2 filesystem, by its filesystem's own magic:
// a directory of any other kind holding a file of the right name proves nothing.
func isCgroup2(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, fmt.Errorf("ask what holds %s: %w", dir, err)
	}

	return st.Type == unix.CGROUP2_SUPER_MAGIC, nil
}
