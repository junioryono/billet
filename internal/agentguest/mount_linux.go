//go:build linux

package agentguest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
)

// cephSuperMagic is CephFS's filesystem magic, as statfs reports a mount's root.
const cephSuperMagic = 0x00c36400

// nfsSuperMagic is NFS's filesystem magic, as statfs reports a mount's root.
const nfsSuperMagic = 0x6969

// nfsType is an NFS 4 mount's filesystem type as the mount table names it.
const nfsType = "nfs4"

// mountInfo is where the kernel lists this process's mounts by id.
const mountInfo = "/proc/self/mountinfo"

// procRoot is where every process's mount namespace and mounts are read.
const procRoot = "/proc"

// cephType is CephFS's filesystem type as the mount table names it.
const cephType = "ceph"

// ErrMounted is a target that already holds a home's mount.
var ErrMounted = errors.New("agentguest: a home is already mounted there")

// homeTypes are the filesystem types a home is mounted as, any of which left mounted is a
// home's client living on.
var homeTypes = []string{cephType, nfsType}

// Mount mounts an owner's home at target with the kernel client, and gives its
// root to uid and gid (negative leaves it root's). A mount whose ownership could not
// be given is unmounted again, so a retry is not refused as already mounted.
//
// THE KEY GOES TO THE KERNEL AND NOWHERE ELSE: in the mount call's data, never in
// argv (no mount.ceph helper runs) and never in a file. The kernel shows it as
// hidden in /proc/mounts.
//
// THROUGH DESCRIPTORS, NEVER A PATH WALKED TWICE. The target's parent is opened
// with no symlink anywhere in its path and kept: every later step names the target
// through it, so renaming an ancestor afterwards (the target may sit in the agent
// user's own directories) moves nothing billet acts on, and a mountpoint cannot be
// renamed out from under it. The target is proved an empty directory that holds no
// mount, mounted on through its own descriptor, and given to uid only when what it
// leads to is a CephFS mount the kernel did not list before this one.
//
// msgr2 IN SECURE MODE, so what the home carries (the agent's login) is encrypted
// between the guest and the cluster, and noshare, so this mount's client is its own.
func Mount(home agentauth.Home, target string, uid, gid int) error {
	if err := home.Validate(); err != nil {
		return err
	}

	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s as a directory: %w", target, err)
	}

	dir := os.NewFile(uintptr(fd), target)
	defer func() { _ = dir.Close() }()

	// A HOME OF ANY KIND THERE IS ONE ALREADY MOUNTED, never mounted over.
	if kind, err := homeKindOf(fd); err != nil {
		return err
	} else if kind != "" {
		return fmt.Errorf("%w: %s", ErrMounted, target)
	}

	if _, err := dir.Readdirnames(1); !errors.Is(err, io.EOF) {
		return fmt.Errorf("agentguest: %s is not an empty directory, and a home is never mounted over files", target)
	}

	// BEFORE THE MOUNT, so the mount this makes is the one CephFS id not listed here.
	before, err := mountIDs(cephType)
	if err != nil {
		return err
	}

	monitors := make([]string, 0, len(home.Monitors))
	for _, m := range home.Monitors {
		monitors = append(monitors, m.String())
	}

	source := home.Entity + "@" + home.FSID + "." + home.FS + "=" + home.Path
	data := "mon_addr=" + strings.Join(monitors, "/") + ",secret=" + home.Key.Reveal() + "," +
		strings.Join(mountOptions(), ",")

	if err := unix.Mount(source, "/proc/self/fd/"+strconv.Itoa(fd), cephType, unix.MS_NOSUID|unix.MS_NODEV,
		data); err != nil {
		// THE ERRNO AND NOTHING OF THE DATA, which holds the key.
		return fmt.Errorf("agentguest: mount the home at %s: %w", target, err)
	}

	if uid < 0 && gid < 0 {
		return nil
	}

	made, err := newIDs(before, cephType)
	if err == nil {
		err = chownRoot(parent, name, uid, gid, made)
	}

	if err != nil {
		if len(made) == 0 {
			return errors.Join(err, fmt.Errorf("agentguest: and which mount at %s is the home could not be told, "+
				"so it stays mounted", target))
		}

		if unmountErr := unmountPinned(parent, name, made, cephType); unmountErr != nil {
			return errors.Join(err, unmountErr)
		}

		return err
	}

	return nil
}

// pinParent opens target's parent with no symlink anywhere in its path, and names
// target's last component, through which every later step reaches it.
func pinParent(target string) (int, string, error) {
	clean := filepath.Clean(target)
	if !filepath.IsAbs(clean) || clean == "/" {
		return -1, "", fmt.Errorf("agentguest: %s is not an absolute path to a directory", target)
	}

	dir, name := filepath.Split(clean)

	parent, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return -1, "", fmt.Errorf("agentguest: open %s with no symlink in its path: %w", dir, err)
	}

	return parent, name, nil
}

// MountNFS mounts an nfs home at target with the kernel's NFS 4.1 client, from its
// server, the guest's gateway, where the node's tunnel carries it to the home's store
// (#1178).
//
// NO CREDENTIAL REACHES THE GUEST: the node's tunnel holds it, and the store forces the
// access point's uid on everything written, so the home's root is never given to anyone
// here. THROUGH DESCRIPTORS, as Mount: the target is proved an empty directory that holds
// no mount, and mounted on through its own descriptor.
//
// HARD, AS AWS ADVISES FOR EFS: a home whose tunnel stops (its node restarting) waits for
// it rather than answering the agent an error for a file it was writing. A reserved
// source port, the kernel's default, since the node's tunnel carries only a connection
// from one, which only root in the guest can make.
func MountNFS(home agentauth.NFSHome, target string) error {
	if err := home.Validate(); err != nil {
		return err
	}

	if !home.Server.Is4() {
		return errors.New("agentguest: an nfs home names no server")
	}

	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s as a directory: %w", target, err)
	}

	dir := os.NewFile(uintptr(fd), target)
	defer func() { _ = dir.Close() }()

	server := home.Server.String()

	// A HOME ALREADY THERE IS THIS ONE ONLY WHEN IT IS NFS FROM THIS SERVER, as the kernel's
	// table says of the mount the target is on: anything else is refused, never taken for
	// the owner's home.
	if kind, err := homeKindOf(fd); err != nil {
		return err
	} else if kind != "" {
		m, err := mountOf(fd)
		if err != nil {
			return err
		}

		if err := nfsHomeMatches(m, home, target); err != nil {
			return err
		}

		return fmt.Errorf("%w: %s", ErrMounted, target)
	}

	if _, err := dir.Readdirnames(1); !errors.Is(err, io.EOF) {
		return fmt.Errorf("agentguest: %s is not an empty directory, and a home is never mounted over files", target)
	}

	// NOR OVER ANOTHER MOUNT, an empty one among them: the target is a directory on its
	// parent's own mount.
	if err := onParentsMount(parent, fd, target); err != nil {
		return err
	}

	data := strings.Join(nfsMountOptions(server, home.Port), ",")

	if err := unix.Mount(server+":/", "/proc/self/fd/"+strconv.Itoa(fd), nfsType, unix.MS_NOSUID|unix.MS_NODEV,
		data); err != nil {
		return fmt.Errorf("agentguest: mount the home at %s: %w", target, err)
	}

	return nil
}

// onParentsMount refuses a target fd that is a mount of its own rather than a directory on
// its parent's mount.
func onParentsMount(parent, fd int, target string) error {
	got, err := mountID(fd)
	if err != nil {
		return err
	}

	want, err := mountID(parent)
	if err != nil {
		return err
	}

	if got != want {
		return fmt.Errorf("agentguest: %s holds a mount of its own, and a home is never mounted over one", target)
	}

	return nil
}

// homeKindOf is the filesystem type of fd's mount when it is a home's (cephType or
// nfsType), or "" for any other.
func homeKindOf(fd int) (string, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return "", fmt.Errorf("agentguest: statfs: %w", err)
	}

	switch st.Type {
	case cephSuperMagic:
		return cephType, nil
	case nfsSuperMagic:
		return nfsType, nil
	default:
		return "", nil
	}
}

// mountLine is one mount as the kernel's table lists it.
type mountLine struct {
	// root is the directory of the filesystem mounted, point where it is mounted.
	root, point    string
	fstype, source string
	// flags are the mount's own, nosuid and nodev among them.
	flags []string
	// options are the filesystem's own, its superblock's: an NFS mount's server address,
	// version and any port not NFS's own among them.
	options []string
}

// nfsHomeMatches refuses a mount that is not home's at target: NFS 4.1, from its server's
// export root, at the target itself, and talking to that server, at its port, as the
// filesystem's own options say. The source names whatever the mount was asked for; addr
// is where the client connects.
func nfsHomeMatches(m mountLine, home agentauth.NFSHome, target string) error {
	server := home.Server.String()
	port := "port=" + strconv.Itoa(int(home.Port))

	ported := home.Port == agentauth.NFSPort
	for _, o := range m.options {
		if strings.HasPrefix(o, "port=") {
			ported = o == port
		}
	}

	switch {
	case m.fstype != nfsType || m.source != server+":/" || m.root != "/" || m.point != filepath.Clean(target):
		return fmt.Errorf("agentguest: %s holds a %s mount that is not this home's", target, m.fstype)
	case !slices.Contains(m.options, "addr="+server) || !slices.Contains(m.options, "vers=4.1") || !ported:
		return fmt.Errorf("agentguest: %s holds an NFS mount of another server, version or port", target)
	case !slices.Contains(m.options, "hard") || !slices.Contains(m.flags, "nosuid") ||
		!slices.Contains(m.flags, "nodev"):
		// MOUNTED AS BILLET MOUNTS A HOME: hard, so a tunnel's pause is waited out, and
		// neither setuid nor devices.
		return fmt.Errorf("agentguest: %s holds an NFS mount that is not hard, nosuid and nodev", target)
	}

	return nil
}

// mountOf is the mount fd is on, as the kernel's table lists it by the mount's id.
func mountOf(fd int) (mountLine, error) {
	id, err := mountID(fd)
	if err != nil {
		return mountLine{}, err
	}

	raw, err := os.ReadFile(mountInfo)
	if err != nil {
		return mountLine{}, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return mountEntry(raw, id)
}

// mountEntry is mount id as mountinfo lists it: its root and mountpoint the fourth and
// fifth fields, and its type and source the two after the lone "-" that ends a line's
// optional fields.
func mountEntry(raw []byte, id uint64) (mountLine, error) {
	want := strconv.FormatUint(id, 10)

	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != want {
			continue
		}

		sep := slices.Index(fields, "-")
		if sep < 6 || sep+2 >= len(fields) {
			return mountLine{}, errors.New("agentguest: the mount table has a line it does not read")
		}

		m := mountLine{root: fields[3], point: fields[4], flags: strings.Split(fields[5], ","),
			fstype: fields[sep+1], source: fields[sep+2]}
		if sep+3 < len(fields) {
			m.options = strings.Split(fields[sep+3], ",")
		}

		return m, nil
	}

	return mountLine{}, fmt.Errorf("agentguest: the mount table does not list mount %d", id)
}

// newIDs is the mounts of fstype the kernel lists now and did not in before.
func newIDs(before map[uint64]string, fstype string) ([]uint64, error) {
	now, err := mountIDs(fstype)
	if err != nil {
		return nil, err
	}

	var made []uint64

	for id := range now {
		if _, held := before[id]; !held {
			made = append(made, id)
		}
	}

	return made, nil
}

// chownRoot gives the root of the mount at parent/name to uid and gid, when that
// mount is one of made.
func chownRoot(parent int, name string, uid, gid int, made []uint64) error {
	root, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open the home's root: %w", err)
	}
	defer func() { _ = unix.Close(root) }()

	id, err := mountID(root)
	if err != nil {
		return err
	}

	if !contains(made, id) {
		return fmt.Errorf("agentguest: %s does not lead to the home just mounted, so it is not given to %d:%d",
			name, uid, gid)
	}

	if err := unix.Fchown(root, uid, gid); err != nil {
		return fmt.Errorf("agentguest: give the home to %d:%d: %w", uid, gid, err)
	}

	return nil
}

// unmountPinned unmounts the mount at parent/name when it is one of want, through
// the pinned parent, and proves it gone from the kernel's table of fstype mounts.
func unmountPinned(parent int, name string, want []uint64, fstype string) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s to unmount it: %w", name, err)
	}

	id, err := mountID(fd)
	if err != nil {
		_ = unix.Close(fd)

		return err
	}

	var st unix.Stat_t

	err = unix.Fstat(fd, &st)
	_ = unix.Close(fd)

	if err != nil {
		return fmt.Errorf("agentguest: stat %s: %w", name, err)
	}

	if !contains(want, id) {
		return fmt.Errorf("agentguest: %s does not lead to the mount to unmount (mount %d), so nothing is unmounted",
			name, id)
	}

	// THROUGH THE PINNED PARENT: the magic link is the parent's inode, so no ancestor
	// is walked again, and name is a mountpoint, which cannot be renamed.
	if err := unix.Unmount("/proc/self/fd/"+strconv.Itoa(parent)+"/"+name, unix.UMOUNT_NOFOLLOW); err != nil {
		return fmt.Errorf("agentguest: unmount %s: %w", name, err)
	}

	if err := provedGone(name, want, fstype); err != nil {
		return err
	}

	// A BIND OF THE MOUNT IS ANOTHER MOUNT OF THE SAME FILESYSTEM, which the unmount
	// left, and with it the client the unmount was to end; so is its copy in another
	// mount namespace.
	dev := strconv.FormatUint(uint64(unix.Major(st.Dev)), 10) + ":" + strconv.FormatUint(uint64(unix.Minor(st.Dev)), 10)

	now, err := mountsEverywhere(procRoot, fstype)
	if err != nil {
		return fmt.Errorf("agentguest: whether %s is mounted elsewhere could not be told: %w", name, err)
	}

	aliases := 0

	for _, d := range now {
		if d == dev {
			aliases++
		}
	}

	if aliases > 0 {
		return fmt.Errorf("agentguest: %s was unmounted, and %d other mounts of the same filesystem remain, so "+
			"its client lives on", name, aliases)
	}

	return nil
}

// Unmount drains a home's writes and unmounts it, the step a suspension's barrier
// takes before the guest is captured (ADR-017), so a restore never resumes a client
// session of this mount.
//
// THE WRITES FIRST, AND A FAILURE KEEPS THE MOUNT: an unmount whose writes could
// not be drained would lose what the agent last wrote to its login. THE MOUNT
// WHOSE WRITES WERE DRAINED IS THE ONE UNMOUNTED AND PROVED GONE, through the
// pinned parent. AND NO HOME AT THE TARGET IS NOT "UNMOUNTED" WHILE A CEPHFS MOUNT
// REMAINS: a target that stopped leading to the home leaves it mounted somewhere,
// which the barrier must not read as done.
//
// A COOPERATIVE DRAIN, NOT A REVOCATION: guest root holds the home's key and can
// mount it again, or make a namespace after the scan. It refuses what a guest's
// own software leaves behind (a bind, a sandbox's copy) and what it cannot read.
func Unmount(target string) error {
	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s: %w", target, err)
	}

	kind, err := homeKindOf(fd)
	if err != nil {
		_ = unix.Close(fd)

		return err
	}

	if kind == "" {
		_ = unix.Close(fd)

		// WHICH KIND OF HOME THERE WAS CANNOT BE TOLD, so a mount of either kind anywhere
		// may be its client living on.
		return noHomeLeft(procRoot, target)
	}

	// ONLY A HOME'S OWN TYPE IS UNMOUNTED: NFS's magic is version 3's too, and a mount of
	// any other kind at the target is not the home's to take away.
	if m, err := mountOf(fd); err != nil || m.fstype != kind {
		_ = unix.Close(fd)

		if err == nil {
			err = fmt.Errorf("agentguest: %s holds a %s mount, not a home's", target, m.fstype)
		}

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

	if err := unmountPinned(parent, name, []uint64{id}, kind); err != nil {
		return err
	}

	// WHAT THE UNMOUNT LAID BARE IS NO HOME EITHER: a home under another mount at the
	// target would be exposed, its writes never drained.
	if err := nothingAt(parent, name); err != nil {
		return err
	}

	// A GUEST HOLDS ONE HOME: a home's mount left anywhere is its client living on, whether
	// a bind or a mount of its own. Of EITHER KIND, since the mount at the target says only
	// what was mounted last there, never which was the home.
	return noHomeLeft(procRoot, target)
}

// nothingAt refuses unless parent/name, opened again, is on no home's filesystem.
func nothingAt(parent int, name string) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open %s again after its unmount: %w", name, err)
	}
	defer func() { _ = unix.Close(fd) }()

	kind, err := homeKindOf(fd)
	if err != nil {
		return err
	}

	if kind != "" {
		return fmt.Errorf("agentguest: %s still holds a %s mount once its home's was unmounted", name, kind)
	}

	return nil
}

// noHomeLeft answers whether the kernel lists no mount of a home's type in any mount
// namespace.
func noHomeLeft(proc, target string) error {
	for _, fstype := range homeTypes {
		remaining, err := mountsEverywhere(proc, fstype)
		if err != nil {
			return fmt.Errorf("agentguest: whether a home is still mounted could not be told: %w", err)
		}

		if len(remaining) > 0 {
			return fmt.Errorf("agentguest: %s holds no home now, and %d %s mounts remain", target, len(remaining),
				fstype)
		}
	}

	return nil
}

// mountsEverywhere is every mount of fstype in every mount namespace a thread is in,
// by id with its device (a mount's id is unique across namespaces). A mount copied
// into another namespace, a sandbox's cloned while the home was mounted, keeps the
// filesystem's client alive after this namespace's is unmounted.
//
// EVERY THREAD, since one may be in a namespace its process's leader is not. A
// namespace is read from a thread whose root is its namespace's root, since the
// kernel leaves out of a thread's table every mount outside its root; one only a
// chrooted thread is in is could-not-tell. So is one held only by an open handle or
// a bind mount of its namespace file, which no thread's table can show. A thread
// that ends while it is read is passed over; any other failure is could-not-tell,
// and that includes a caller that is not root.
func mountsEverywhere(proc, fstype string) (map[uint64]string, error) {
	pids, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("agentguest: list the processes: %w", err)
	}

	gone := func(err error) bool { return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) }
	numeric := func(name string) bool { _, err := strconv.ParseUint(name, 10, 64); return err == nil }

	read := map[uint64]bool{}       // namespaces whose whole table was read
	unreadable := map[uint64]bool{} // namespaces seen only through a chrooted thread
	held := map[uint64]bool{}       // namespaces a handle or a bind mount holds
	all := map[uint64]string{}

	for _, pid := range pids {
		if !numeric(pid.Name()) {
			continue
		}

		tasks, err := os.ReadDir(filepath.Join(proc, pid.Name(), "task"))
		if err != nil {
			if gone(err) {
				continue
			}

			return nil, fmt.Errorf("agentguest: list the threads of process %s: %w", pid.Name(), err)
		}

		for _, task := range tasks {
			if !numeric(task.Name()) {
				continue
			}

			dir := filepath.Join(proc, pid.Name(), "task", task.Name())

			var st unix.Stat_t
			if err := unix.Stat(filepath.Join(dir, "ns", "mnt"), &st); err != nil {
				if gone(err) {
					continue
				}

				return nil, fmt.Errorf("agentguest: read the mount namespace of thread %s: %w", task.Name(), err)
			}

			if read[st.Ino] {
				continue
			}

			root, err := os.Readlink(filepath.Join(dir, "root"))
			if err != nil {
				if gone(err) {
					continue
				}

				return nil, fmt.Errorf("agentguest: read the root of thread %s: %w", task.Name(), err)
			}

			if root != "/" {
				unreadable[st.Ino] = true

				continue
			}

			// A THREAD THAT EXITED AND IS NOT YET REAPED ANSWERS EINVAL here, after its
			// namespace was read (measured, Linux 7.0): ended, not unreadable.
			raw, err := os.ReadFile(filepath.Join(dir, "mountinfo"))
			if err != nil {
				if gone(err) || errors.Is(err, unix.EINVAL) {
					continue
				}

				return nil, fmt.Errorf("agentguest: read the mounts of thread %s: %w", task.Name(), err)
			}

			ids, err := parseMountIDs(raw, fstype)
			if err != nil {
				return nil, err
			}

			for _, n := range boundNamespaces(raw) {
				held[n] = true
			}

			read[st.Ino] = true

			for id, dev := range ids {
				all[id] = dev
			}
		}

		if err := handledNamespaces(filepath.Join(proc, pid.Name(), "fd"), held, gone); err != nil {
			return nil, err
		}
	}

	for _, set := range []map[uint64]bool{unreadable, held} {
		for ns := range set {
			if !read[ns] {
				return nil, fmt.Errorf("agentguest: mount namespace %d is held by a handle, a bind mount or a "+
					"chrooted thread alone, so whether it holds a home could not be read", ns)
			}
		}
	}

	return all, nil
}

// handledNamespaces adds to held every mount namespace a process holds a handle to.
func handledNamespaces(fds string, held map[uint64]bool, gone func(error) bool) error {
	entries, err := os.ReadDir(fds)
	if err != nil {
		if gone(err) {
			return nil
		}

		return fmt.Errorf("agentguest: list the handles of %s: %w", fds, err)
	}

	for _, e := range entries {
		to, err := os.Readlink(filepath.Join(fds, e.Name()))
		if err != nil {
			if gone(err) {
				continue
			}

			return fmt.Errorf("agentguest: read handle %s of %s: %w", e.Name(), fds, err)
		}

		if n, ok := namespaceNumber(to); ok {
			held[n] = true
		}
	}

	return nil
}

// boundNamespaces is every mount namespace a mount table shows bound to a path (an
// nsfs mount whose root is mnt:[N]).
func boundNamespaces(raw []byte) []uint64 {
	var out []uint64

	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)

		sep := slices.Index(fields, "-")
		if sep < 4 || sep+1 >= len(fields) || fields[sep+1] != "nsfs" {
			continue
		}

		if n, ok := namespaceNumber(fields[3]); ok {
			out = append(out, n)
		}
	}

	return out
}

// namespaceNumber reads mnt:[N], the name the kernel gives a mount namespace.
func namespaceNumber(name string) (uint64, bool) {
	inner, ok := strings.CutPrefix(name, "mnt:[")
	if !ok {
		return 0, false
	}

	inner, ok = strings.CutSuffix(inner, "]")
	if !ok {
		return 0, false
	}

	n, err := strconv.ParseUint(inner, 10, 64)

	return n, err == nil
}

// provedGone answers whether the kernel no longer lists any of ids among fstype.
func provedGone(target string, ids []uint64, fstype string) error {
	now, err := mountIDs(fstype)
	if err != nil {
		return fmt.Errorf("agentguest: whether %s is unmounted could not be told: %w", target, err)
	}

	for _, id := range ids {
		if _, held := now[id]; held {
			return fmt.Errorf("agentguest: the mount at %s is still mounted (mount %d)", target, id)
		}
	}

	return nil
}

func contains(ids []uint64, id uint64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}

	return false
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

// mountIDs is every mount of fstype the kernel lists for this process, by id, with
// its device.
func mountIDs(fstype string) (map[uint64]string, error) {
	raw, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return parseMountIDs(raw, fstype)
}

// parseMountIDs reads mountinfo into each mount of fstype's id and its device
// (major:minor): an id first, the device third, and the filesystem type after the
// lone "-" that ends the optional fields.
func parseMountIDs(raw []byte, fstype string) (map[uint64]string, error) {
	ids := map[uint64]string{}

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

		if sep < 3 || sep+1 >= len(fields) {
			return nil, errors.New("agentguest: the mount table has a line it does not read")
		}

		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return nil, errors.New("agentguest: the mount table has a line without an id")
		}

		if fields[sep+1] == fstype {
			ids[id] = fields[2]
		}
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return ids, nil
}

// makeAgentDirs makes each agent's directory in the home mounted at target, 0700, and
// gives it to owner when chown says the home keeps the ownership its client gives. The
// home is a mount of fstype (cephType or nfsType).
//
// THROUGH THE MOUNTED ROOT'S DESCRIPTOR, NO LINK FOLLOWED: a directory the agent or
// anything of the owner's replaced with a link since is refused rather than followed,
// so nothing billet does as root lands outside the home. One already there is kept,
// held to 0700 and its owner.
func makeAgentDirs(target, fstype string, nfs *agentauth.NFSHome, owner HomeOwner, chown bool) error {
	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	root, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("agentguest: open the home at %s: %w", target, err)
	}
	defer func() { _ = unix.Close(root) }()

	// STILL THE HOME: what the name leads to now is proved a root of the home's filesystem,
	// mounted at the target itself, before anything in it is given away, never assumed from
	// the mount a moment ago.
	if kind, err := homeKindOf(root); err != nil {
		return err
	} else if kind != fstype {
		return fmt.Errorf("agentguest: %s holds no home now", target)
	}

	m, err := mountOf(root)
	if err != nil {
		return err
	}

	if m.point != filepath.Clean(target) {
		return fmt.Errorf("agentguest: %s is inside a mount at %s, not a home mounted there", target, m.point)
	}

	// AN NFS HOME IS THIS HOME, on this descriptor, before anything in it is given away: the
	// mount that was made a moment ago may have been replaced at the same path since.
	if nfs != nil {
		if err := nfsHomeMatches(m, *nfs, target); err != nil {
			return err
		}
	}

	// THE ROOT THE ACCOUNT TRAVERSES, given to it again on every push: a mount kept after
	// its first chown failed (which mount it was could not be told) is found mounted the
	// next time, and its root would otherwise stay root's 0700, closed to the agent.
	if chown {
		if err := unix.Fchown(root, owner.UID, owner.GID); err != nil {
			return fmt.Errorf("agentguest: give the home at %s to %d:%d: %w", target, owner.UID, owner.GID, err)
		}
	}

	for _, dir := range []string{agentauth.HomeClaudeDir, agentauth.HomeCodexDir} {
		if err := unix.Mkdirat(root, dir, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("agentguest: make %s in the home: %w", dir, err)
		}

		if err := holdAgentDir(root, dir, owner, chown); err != nil {
			return err
		}
	}

	return nil
}

// holdAgentDir holds one agent directory under root to 0700 and, when chown, to owner.
func holdAgentDir(root int, dir string, owner HomeOwner, chown bool) error {
	// BENEATH THE HOME AND ON ITS MOUNT, no link followed: a directory the owner's other
	// workspaces share is opened only as what it is in the home.
	fd, err := unix.Openat2(root, dir, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return fmt.Errorf("agentguest: open %s in the home as a directory: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()

	if chown {
		if err := unix.Fchown(fd, owner.UID, owner.GID); err != nil {
			return fmt.Errorf("agentguest: give %s in the home to %d:%d: %w", dir, owner.UID, owner.GID, err)
		}
	}

	if err := unix.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("agentguest: hold %s in the home to 0700: %w", dir, err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("agentguest: stat %s in the home: %w", dir, err)
	}

	switch {
	case st.Mode&0o7777 != 0o700:
		return fmt.Errorf("agentguest: %s in the home is %#o, not 0700", dir, st.Mode&0o7777)
	case chown && (int(st.Uid) != owner.UID || int(st.Gid) != owner.GID):
		return fmt.Errorf("agentguest: %s in the home is %d:%d, not %d:%d", dir, st.Uid, st.Gid, owner.UID, owner.GID)
	}

	return nil
}
