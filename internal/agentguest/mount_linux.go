//go:build linux

package agentguest

import (
	"bufio"
	"bytes"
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

// mountInfo is where the kernel lists this process's mounts by id.
const mountInfo = "/proc/self/mountinfo"

// ErrMounted is a target that already holds a CephFS mount.
var ErrMounted = errors.New("agentguest: a home is already mounted there")

// Mount mounts an owner's home at target with the kernel client, and gives its
// root to uid and gid (negative leaves it root's). A mount whose ownership could not
// be given is unmounted again, so a retry is not refused as already mounted.
//
// THE KEY GOES TO THE KERNEL AND NOWHERE ELSE: in the mount call's data, never in
// argv (no mount.ceph helper runs) and never in a file. The kernel shows it as
// hidden in /proc/mounts.
//
// THROUGH THE DESCRIPTOR OF THE DIRECTORY THAT WAS CHECKED: the target is opened
// without following a symlink, proved an empty directory that holds no mount
// already, and mounted on through /proc/self/fd, so a path swapped after the check
// is not where the home lands. AND OWNERSHIP ONLY TO THE MOUNT JUST MADE: what the
// path leads to afterwards is given to uid only when it is a CephFS mount whose id
// the kernel did not list before this mount, which only this mount can be, because
// only root mounts and the target's ancestors may be the agent user's to swap.
//
// msgr2 IN SECURE MODE, so what the home carries (the agent's login) is encrypted
// between the guest and the cluster, and noshare, so this mount's client is its own.
func Mount(home agentauth.Home, target string, uid, gid int) error {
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

	// BEFORE THE MOUNT, so the mount this makes is the one CephFS id not listed here.
	before, err := cephMounts()
	if err != nil {
		return err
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

	if uid < 0 && gid < 0 {
		return nil
	}

	if err := chownRoot(target, uid, gid, before); err != nil {
		if unmountErr := unmountProved(target, before); unmountErr != nil {
			return errors.Join(err, unmountErr)
		}

		return err
	}

	return nil
}

// chownRoot gives the root of the mount just made at target to uid and gid: a
// CephFS mount the kernel did not list in before.
func chownRoot(target string, uid, gid int, before map[uint64]bool) error {
	root, err := unix.Open(target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open the home's root: %w", err)
	}
	defer func() { _ = unix.Close(root) }()

	id, err := mountID(root)
	if err != nil {
		return err
	}

	now, err := cephMounts()
	if err != nil {
		return err
	}

	if !now[id] || before[id] {
		return fmt.Errorf("agentguest: %s does not lead to the home just mounted, so it is not given to %d:%d",
			target, uid, gid)
	}

	if err := unix.Fchown(root, uid, gid); err != nil {
		return fmt.Errorf("agentguest: give the home to %d:%d: %w", uid, gid, err)
	}

	return nil
}

// unmountProved unmounts the CephFS mount at target that is not in before, and
// proves it gone.
func unmountProved(target string, before map[uint64]bool) error {
	now, err := cephMounts()
	if err != nil {
		return fmt.Errorf("agentguest: and whether the home at %s is still mounted could not be told: %w", target, err)
	}

	var made []uint64

	for id := range now {
		if !before[id] {
			made = append(made, id)
		}
	}

	if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
		return fmt.Errorf("agentguest: and the home at %s stays mounted: %w", target, err)
	}

	return provedGone(target, made)
}

// Unmount drains a home's writes and unmounts it, the step a suspension's barrier
// takes before the guest is captured (ADR-017), so a restore never resumes a client
// session of this mount. A target holding no home is an answer, not an error.
//
// THE WRITES FIRST, AND A FAILURE KEEPS THE MOUNT: an unmount whose writes could
// not be drained would lose what the agent last wrote to its login. AND THE MOUNT
// WHOSE WRITES WERE DRAINED IS THE ONE PROVED GONE: its id is read from the
// descriptor that was synced, and the unmount succeeds only once the kernel no
// longer lists it, so a path swapped between the two cannot report a home unmounted
// that is still mounted somewhere else.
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

	id, err := mountID(fd)
	if err != nil {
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

	return provedGone(target, []uint64{id})
}

// provedGone answers whether the kernel no longer lists any of ids.
func provedGone(target string, ids []uint64) error {
	now, err := cephMounts()
	if err != nil {
		return fmt.Errorf("agentguest: whether the home at %s is unmounted could not be told: %w", target, err)
	}

	for _, id := range ids {
		if now[id] {
			return fmt.Errorf("agentguest: the home that was at %s is still mounted (mount %d): the path no "+
				"longer leads to it", target, id)
		}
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

// mountID is the kernel's id for the mount fd is on (statx, Linux 5.8 and later).
func mountID(fd int) (uint64, error) {
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &stx); err != nil {
		return 0, fmt.Errorf("agentguest: statx: %w", err)
	}

	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("agentguest: this kernel does not say which mount a file is on")
	}

	return stx.Mnt_id, nil
}

// cephMounts is the ids of every CephFS mount the kernel lists for this process.
func cephMounts() (map[uint64]bool, error) {
	raw, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return parseCephMounts(raw)
}

// parseCephMounts reads mountinfo: an id first, and the filesystem type after the
// lone "-" that ends the optional fields.
func parseCephMounts(raw []byte) (map[uint64]bool, error) {
	ids := map[uint64]bool{}

	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		sep := -1

		for i, f := range fields {
			if f == "-" {
				sep = i

				break
			}
		}

		if len(fields) == 0 || sep < 0 || sep+1 >= len(fields) {
			return nil, errors.New("agentguest: the mount table has a line it does not read")
		}

		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return nil, errors.New("agentguest: the mount table has a line without an id")
		}

		if fields[sep+1] == "ceph" {
			ids[id] = true
		}
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return ids, nil
}
