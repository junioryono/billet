//go:build linux

package images

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// reclaimRecordedMount takes down the mount at mnt that a pull recorded, once it is
// proved to be one, and answers nil when nothing of a pull's is mounted there any
// more. NOTHING ON THE WAY IS A LINK: the path is opened with RESOLVE_NO_SYMLINKS, the
// mount it reaches is judged by its id, and it is detached through that same
// descriptor, so a path changed after the judgement detaches nothing else.
func reclaimRecordedMount(mnt string) error {
	fd, err := unix.Openat2(unix.AT_FDCWD, mnt, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("cannot open %s without following a link: %w", mnt, err)
	}

	defer func() { _ = unix.Close(fd) }()

	var st unix.Statx_t

	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err != nil {
		return fmt.Errorf("cannot ask the kernel about %s: %w", mnt, err)
	}

	if st.Mask&unix.STATX_MNT_ID == 0 || st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return fmt.Errorf("the kernel did not say whether %s is a mount", mnt)
	}

	if st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return nil
	}

	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("cannot read this process's mounts: %w", err)
	}

	entry, found, err := findMount(mountinfo, st.Mnt_id)
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("%s is a mount the kernel does not list", mnt)
	}

	var backing []byte

	if loopDevice.MatchString(entry.source) {
		backing, err = os.ReadFile("/sys/block/" + filepath.Base(entry.source) + "/loop/backing_file")
		if err != nil {
			return fmt.Errorf("cannot read which file %s holds: %w", entry.source, err)
		}
	}

	if err := judgeRecordedMount(entry, mnt, string(backing)); err != nil {
		return err
	}

	if err := unix.Unmount(fmt.Sprintf("/proc/self/fd/%d", fd), unix.MNT_DETACH); err != nil {
		return fmt.Errorf("cannot detach %s: %w", mnt, err)
	}

	return nil
}

// mountOrigin is where this process would take a mount: its boot and its mount
// namespace. A seam, so a test names both.
var mountOrigin = func() (string, string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", "", fmt.Errorf("cannot read this boot's id: %w", err)
	}

	namespace, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		return "", "", fmt.Errorf("cannot read this process's mount namespace: %w", err)
	}

	return strings.TrimSpace(string(boot)), namespace, nil
}

// namespaceHeld says whether any process is in the mount namespace ns. A process that
// ended while it was read is not in it; any other failure to read one could not tell.
// A seam, so a test answers it.
var namespaceHeld = func(ns string) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, fmt.Errorf("cannot list processes: %w", err)
	}

	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}

		got, err := os.Readlink("/proc/" + entry.Name() + "/ns/mnt")
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("cannot read process %s's mount namespace: %w", entry.Name(), err)
		}

		if got == ns {
			return true, nil
		}
	}

	return false, nil
}
