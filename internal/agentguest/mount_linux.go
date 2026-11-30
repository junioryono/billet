//go:build linux

package agentguest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
)

// cephSuperMagic is CephFS's filesystem magic, as statfs reports a mount's root.
const cephSuperMagic = 0x00c36400

// ErrMounted is a target that already holds a CephFS mount.
var ErrMounted = errors.New("agentguest: a home is already mounted there")

// Mount mounts an owner's home at target with the kernel client, and gives its
// root to owner (a uid; negative leaves it root's).
//
// THE KEY GOES TO THE KERNEL AND NOWHERE ELSE: in the mount call's data, never in
// argv (no mount.ceph helper runs) and never in a file. The kernel shows it as
// hidden in /proc/mounts.
//
// THROUGH THE DESCRIPTOR OF THE DIRECTORY THAT WAS CHECKED: the target is opened
// without following a symlink, proved an empty directory that holds no mount
// already, and mounted on through /proc/self/fd, so a path swapped after the check
// is not where the home lands.
//
// msgr2 IN SECURE MODE, so what the home carries (the agent's login) is encrypted
// between the guest and the cluster, and noshare, so this mount's client is its own.
func Mount(home agentauth.Home, target string, owner int) error {
	if err := home.Validate(); err != nil {
		return err
	}

	fd, err := unix.Open(target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s as a directory: %w", target, err)
	}

	dir := os.NewFile(uintptr(fd), target)
	defer func() { _ = dir.Close() }()

	if mounted, err := isCeph(fd); err != nil {
		return err
	} else if mounted {
		return fmt.Errorf("%w: %s", ErrMounted, target)
	}

	if _, err := dir.Readdirnames(1); !errors.Is(err, io.EOF) {
		return fmt.Errorf("agentguest: %s is not an empty directory, and a home is never mounted over files", target)
	}

	monitors := make([]string, 0, len(home.Monitors))
	for _, m := range home.Monitors {
		monitors = append(monitors, m.String())
	}

	source := home.Entity + "@" + home.FSID + "." + home.FS + "=" + home.Path
	data := "mon_addr=" + strings.Join(monitors, "/") + ",secret=" + home.Key.Reveal() + ",ms_mode=secure,noshare"

	if err := unix.Mount(source, "/proc/self/fd/"+strconv.Itoa(fd), "ceph", unix.MS_NOSUID|unix.MS_NODEV,
		data); err != nil {
		// THE ERRNO AND NOTHING OF THE DATA, which holds the key.
		return fmt.Errorf("agentguest: mount the home at %s: %w", target, err)
	}

	if owner < 0 {
		return nil
	}

	root, err := unix.Open(target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open the home's root: %w", err)
	}
	defer func() { _ = unix.Close(root) }()

	if mounted, err := isCeph(root); err != nil || !mounted {
		return fmt.Errorf("agentguest: %s is not the home just mounted, so it is not given to %d", target, owner)
	}

	if err := unix.Fchown(root, owner, owner); err != nil {
		return fmt.Errorf("agentguest: give the home to %d: %w", owner, err)
	}

	return nil
}

// Unmount drains a home's writes and unmounts it, the step a suspension's barrier
// takes before the guest is captured (ADR-017), so a restore never resumes a client
// session of this mount. A target holding no home is an answer, not an error.
//
// THE WRITES FIRST, AND A FAILURE KEEPS THE MOUNT: an unmount whose writes could
// not be drained would lose what the agent last wrote to its login.
func Unmount(target string) error {
	fd, err := unix.Open(target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s: %w", target, err)
	}

	mounted, err := isCeph(fd)
	if err != nil || !mounted {
		_ = unix.Close(fd)

		return err
	}

	if err := unix.Syncfs(fd); err != nil {
		_ = unix.Close(fd)

		return fmt.Errorf("agentguest: drain the home's writes at %s, so it stays mounted: %w", target, err)
	}

	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("agentguest: close %s: %w", target, err)
	}

	if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
		return fmt.Errorf("agentguest: unmount the home at %s: %w", target, err)
	}

	return nil
}

// isCeph answers whether fd's filesystem is CephFS.
func isCeph(fd int) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return false, fmt.Errorf("agentguest: statfs: %w", err)
	}

	return st.Type == cephSuperMagic, nil
}
