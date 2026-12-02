//go:build linux

package agentguest

import (
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
)

func aHome() agentauth.Home {
	return agentauth.Home{
		FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
		Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
		FS:       "homes",
		Path:     "/volumes/billet/h0/630acf60-1373-4b66-97ea-36306f84bb09",
		Entity:   "billet-home-billet-h0",
		Key:      "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA==",
	}
}

// WHAT A HOME IS NEVER MOUNTED ON IS REFUSED BEFORE THE KERNEL IS ASKED: a symlink,
// a file, a directory with files in it, and a home that is not valid.
func TestAHomeIsNeverMountedWhereItShouldNotBe(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	full := filepath.Join(dir, "full")
	if err := os.Mkdir(full, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(full, "login"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		target string
		home   agentauth.Home
		want   string
	}{
		"a symlink":       {link, aHome(), "as a directory"},
		"a file":          {file, aHome(), "as a directory"},
		"files in it":     {full, aHome(), "not an empty directory"},
		"an invalid home": {empty, agentauth.Home{}, "fsid"},
	} {
		err := Mount(tc.home, tc.target, -1, -1)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}

		if err != nil && strings.Contains(err.Error(), aHome().Key.Reveal()) {
			t.Errorf("%s: the refusal quotes the key: %v", name, err)
		}
	}
}

// A TARGET WITH NO HOME ON IT IS ALREADY UNMOUNTED: an answer, not an error.
func TestUnmountingWhereNoHomeIsMountedIsAnAnswer(t *testing.T) {
	t.Parallel()

	// ONLY ROOT READS EVERY NAMESPACE; off root the answer is could-not-tell, which
	// TestEveryMountNamespaceIsReadOnce holds through noHomeLeft on a /proc of its own.
	if os.Geteuid() == 0 {
		if err := Unmount(t.TempDir()); err != nil {
			t.Errorf("Unmount of a plain directory: %v", err)
		}
	}

	if err := Unmount(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("Unmount of a path that is not there read as unmounted")
	}
}

// THE MOUNT TABLE IS READ BY ID, DEVICE AND TYPE, and a line it cannot read is could-not-tell,
// never a table without the home in it.
func TestTheMountTableIsReadByIDAndType(t *testing.T) {
	t.Parallel()

	ids, err := parseMountIDs([]byte("22 1 0:21 / /proc rw,nosuid shared:5 - proc proc rw\n"+
		"512 29 0:55 /volumes/billet/h0/uuid /home/agent/.claude rw,nosuid,nodev shared:300 - ceph "+
		"billet-home-billet-h0@3ca15a40.homes=/volumes/billet/h0/uuid rw,secret=<hidden>\n"+
		"513 29 0:56 / /mnt/x rw - ceph x rw\n"), cephType)
	if err != nil || len(ids) != 2 || ids[512] != "0:55" || ids[513] != "0:56" {
		t.Fatalf("ids %v, %v", ids, err)
	}

	for name, line := range map[string]string{
		"no separator": "22 1 0:21 / /proc rw proc proc rw\n",
		"no type":      "22 1 0:21 / /proc rw -\n",
		"no id":        "x 1 0:21 / /proc rw - proc proc rw\n",
		"no device":    "22 1 - proc proc rw\n",
	} {
		if _, err := parseMountIDs([]byte(line), cephType); err == nil {
			t.Errorf("%s: read as a table", name)
		}
	}
}

// A MOUNT'S TYPE AND SOURCE ARE READ FROM ITS OWN LINE, BY ITS ID: what a home already at
// its target is judged by, and a table that does not list it, or a line that does not
// read, is no answer.
func TestAMountsTypeAndSourceAreReadByItsID(t *testing.T) {
	t.Parallel()

	table := []byte("22 1 0:21 / /proc rw,nosuid shared:5 - proc proc rw\n" +
		"700 29 0:80 / /var/lib/billet/home rw,nosuid,nodev - nfs4 172.16.0.1:/ rw,vers=4.1,addr=172.16.0.1\n" +
		"701 29 0:81 / /mnt/other rw shared:9 master:2 - nfs4 10.9.9.9:/export rw\n")

	for id, want := range map[uint64]mountLine{
		700: {root: "/", point: "/var/lib/billet/home", flags: []string{"rw", "nosuid", "nodev"}, fstype: "nfs4",
			source: "172.16.0.1:/", options: []string{"rw", "vers=4.1", "addr=172.16.0.1"}},
		701: {root: "/", point: "/mnt/other", flags: []string{"rw"}, fstype: "nfs4", source: "10.9.9.9:/export",
			options: []string{"rw"}},
		22: {root: "/", point: "/proc", flags: []string{"rw", "nosuid"}, fstype: "proc", source: "proc",
			options: []string{"rw"}},
	} {
		got, err := mountEntry(table, id)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("mount %d read as %+v, %v; want %+v", id, got, err, want)
		}
	}

	// AN NFS MOUNT IS THE HOME ONLY AS ITS SERVER, VERSION, PORT AND PLACE ALL SAY.
	home := agentauth.NFSHome{Server: netip.MustParseAddr("172.16.0.1"), Port: agentauth.NFSPort,
		FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}
	good := mountLine{root: "/", point: "/var/lib/billet/home", flags: []string{"rw", "nosuid", "nodev", "relatime"},
		fstype: "nfs4", source: "172.16.0.1:/", options: []string{"rw", "vers=4.1", "hard", "addr=172.16.0.1"}}

	if err := nfsHomeMatches(good, home, "/var/lib/billet/home"); err != nil {
		t.Errorf("the home's own mount is refused: %v", err)
	}

	for name, change := range map[string]func(*mountLine){
		"another type":       func(m *mountLine) { m.fstype = "ceph" },
		"another source":     func(m *mountLine) { m.source = "172.16.0.2:/" },
		"a subdirectory":     func(m *mountLine) { m.root = "/homes" },
		"another mountpoint": func(m *mountLine) { m.point = "/var/lib/billet" },
		"another peer":       func(m *mountLine) { m.options = []string{"rw", "vers=4.1", "hard", "addr=10.9.9.9"} },
		"another version":    func(m *mountLine) { m.options = []string{"rw", "vers=4.0", "hard", "addr=172.16.0.1"} },
		"another port":       func(m *mountLine) { m.options = append(m.options, "port=2050") },
		"no options at all":  func(m *mountLine) { m.options = nil },
		"a soft mount":       func(m *mountLine) { m.options = []string{"rw", "vers=4.1", "soft", "addr=172.16.0.1"} },
		"setuid allowed":     func(m *mountLine) { m.flags = []string{"rw", "nodev"} },
		"devices allowed":    func(m *mountLine) { m.flags = []string{"rw", "nosuid"} },
	} {
		m := good
		m.options = slices.Clone(good.options)
		m.flags = slices.Clone(good.flags)
		change(&m)

		if err := nfsHomeMatches(m, home, "/var/lib/billet/home"); err == nil {
			t.Errorf("a mount with %s was taken for the home", name)
		}
	}

	if _, err := mountEntry(table, 999); err == nil {
		t.Error("a mount the table does not list was read")
	}

	if _, err := mountEntry([]byte("700 29 0:80 / /h rw - nfs4\n"), 700); err == nil {
		t.Error("a line with no source was read")
	}
}

// EVERY MOUNT NAMESPACE IS READ, ONCE, FROM A THREAD THAT SEES ALL OF IT: a home's
// mount copied into a sandbox's namespace is found, a thread that ended while it was
// read is passed over, and one that cannot be read, a namespace only a chrooted thread
// is in, and one only a handle or a bind mount holds are could-not-tell.
func TestEveryMountNamespaceIsReadOnce(t *testing.T) {
	t.Parallel()

	const host = "22 1 0:21 / /proc rw - proc proc rw\n"

	type thread struct{ pid, tid, ns, root, mounts string }

	build := func(t *testing.T, threads []thread, handles map[string]string) string {
		t.Helper()

		proc := t.TempDir()
		ns := map[string]string{}
		inode := map[string]uint64{}

		for _, th := range threads {
			dir := filepath.Join(proc, th.pid, "task", th.tid)
			if err := os.MkdirAll(filepath.Join(dir, "ns"), 0o700); err != nil {
				t.Fatal(err)
			}

			at := filepath.Join(dir, "ns", "mnt")

			if first, ok := ns[th.ns]; ok {
				if err := os.Link(first, at); err != nil {
					t.Fatal(err)
				}
			} else if th.ns == "gone" {
				if err := os.Symlink("nowhere", at); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(at, nil, 0o600); err != nil {
					t.Fatal(err)
				}

				var st unix.Stat_t
				if err := unix.Stat(at, &st); err != nil {
					t.Fatal(err)
				}

				ns[th.ns], inode[th.ns] = at, st.Ino
			}

			if err := os.Symlink(th.root, filepath.Join(dir, "root")); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(dir, "mountinfo"), []byte(th.mounts), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		for pidFd, nsName := range handles {
			pid, fd, _ := strings.Cut(pidFd, "/")
			if err := os.MkdirAll(filepath.Join(proc, pid, "fd"), 0o700); err != nil {
				t.Fatal(err)
			}

			to := nsName
			if n, ok := inode[nsName]; ok {
				to = "mnt:[" + strconv.FormatUint(n, 10) + "]"
			}

			if err := os.Symlink(to, filepath.Join(proc, pid, "fd", fd)); err != nil {
				t.Fatal(err)
			}
		}

		return proc
	}

	sandbox := host + "600 29 0:70 /volumes/billet/h0/uuid /home/agent rw - ceph x rw\n"

	t.Run("found", func(t *testing.T) {
		t.Parallel()

		proc := build(t, []thread{
			{"1", "1", "a", "/", host},
			// THE SAME NAMESPACE, read once: its table is not read again.
			{"1", "2", "a", "/", "not a table\n"},
			// A THREAD IN A SANDBOX'S NAMESPACE its leader is not in, holding a copy.
			{"7", "7", "a", "/", host},
			{"7", "8", "b", "/", sandbox},
			// A THREAD THAT ENDED.
			{"9", "9", "gone", "/", "not a table\n"},
			// A CHROOTED THREAD in a namespace another thread shows whole.
			{"10", "10", "b", "/srv/jail", "not a table\n"},
		}, map[string]string{"7/3": "b", "7/4": "socket:[123]"})

		got, err := mountsEverywhere(proc, cephType)
		if err != nil || len(got) != 1 || got[600] != "0:70" {
			t.Fatalf("mounts %v, %v; want mount 600 on 0:70", got, err)
		}

		// UNMOUNT'S LAST WORD READS EVERY NAMESPACE, so the sandbox's copy refuses it.
		if err := noHomeLeft(proc, "/home/agent"); err == nil || !strings.Contains(err.Error(), "1 ceph mounts remain") {
			t.Fatalf("noHomeLeft with a copy in a sandbox's namespace answered %v", err)
		}
	})

	t.Run("clear", func(t *testing.T) {
		t.Parallel()

		proc := build(t, []thread{{"1", "1", "a", "/", host}, {"7", "8", "b", "/", host}}, nil)
		if err := noHomeLeft(proc, "/home/agent"); err != nil {
			t.Fatalf("noHomeLeft with no home mounted anywhere answered %v", err)
		}
	})

	// A MOUNT OF EITHER HOME KIND LEFT ANYWHERE HOLDS THE UNMOUNT BACK: the target says only
	// what was mounted there last, never which was the home.
	t.Run("an nfs4 mount", func(t *testing.T) {
		t.Parallel()

		nfs := host + "601 29 0:71 / /mnt/data rw - nfs4 10.0.0.5:/ rw\n"
		proc := build(t, []thread{{"1", "1", "a", "/", host}, {"9", "9", "c", "/", nfs}}, nil)

		if err := noHomeLeft(proc, "/home/agent"); err == nil || !strings.Contains(err.Error(), "1 nfs4 mounts remain") {
			t.Errorf("the check with an nfs4 mount left answered %v", err)
		}
	})

	for name, threads := range map[string][]thread{
		"a namespace only a chrooted thread is in": {{"1", "1", "a", "/", host}, {"5", "5", "c", "/srv/jail", sandbox}},
		"a table that cannot be read":              {{"1", "1", "a", "/", host}, {"5", "5", "c", "/", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			proc := build(t, threads, nil)

			if name == "a table that cannot be read" {
				at := filepath.Join(proc, "5", "task", "5", "mountinfo")
				if err := os.Remove(at); err != nil {
					t.Fatal(err)
				}

				if err := os.Mkdir(at, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			want := map[string]string{
				"a namespace only a chrooted thread is in": "a chrooted thread alone",
				"a table that cannot be read":              "read the mounts of thread 5",
			}[name]

			if got, err := mountsEverywhere(proc, cephType); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("answered %v, %v; want a refusal saying %q", got, err, want)
			}
		})
	}

	// HELD BY A HANDLE OR A BIND MOUNT, A NAMESPACE NO THREAD IS IN IS NOT READ.
	t.Run("held alone", func(t *testing.T) {
		t.Parallel()

		proc := build(t, []thread{{"1", "1", "a", "/", host}}, map[string]string{"1/5": "mnt:[4026532999]"})
		if got, err := mountsEverywhere(proc, cephType); err == nil || !strings.Contains(err.Error(), "4026532999") {
			t.Fatalf("a namespace held by a handle alone answered %v, %v", got, err)
		}

		proc = build(t, []thread{{"1", "1", "a", "/",
			host + "700 22 0:4 mnt:[4026532998] /run/sandbox/ns rw - nsfs nsfs rw\n"}}, nil)
		if got, err := mountsEverywhere(proc, cephType); err == nil || !strings.Contains(err.Error(), "4026532998") {
			t.Fatalf("a namespace held by a bind mount alone answered %v, %v", got, err)
		}
	})
}

// A MOUNT'S ID FROM statx IS ONE THE TABLE LISTS: what Unmount and a mount's
// ownership are proved by.
func TestAMountIDIsOneTheTableLists(t *testing.T) {
	t.Parallel()

	fd, err := unix.Open("/proc", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()

	id, err := mountID(fd)
	if err != nil {
		t.Fatalf("mountID: %v", err)
	}

	raw, err := os.ReadFile(mountInfo)
	if err != nil {
		t.Fatal(err)
	}

	listed := false

	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.HasPrefix(line, strconv.FormatUint(id, 10)+" ") {
			listed = true
		}
	}

	if !listed {
		t.Errorf("mount %d is not in the table", id)
	}
}

// A PINNED UNMOUNT REMOVES THE MOUNT IT NAMES AND NOTHING ELSE, even after an
// ancestor of the target is renamed and a plain directory put where the target was:
// on tmpfs, as root, in a mount namespace that is thrown away
// (BILLET_TEST_MOUNT_NS=1 under `unshare -m --propagation private`).
func TestAPinnedUnmountRemovesTheMountItNamesAndNothingElse(t *testing.T) {
	if os.Getenv("BILLET_TEST_MOUNT_NS") == "" || os.Geteuid() != 0 {
		t.Skip("set BILLET_TEST_MOUNT_NS=1 and run as root in a private mount namespace to run this")
	}

	base := filepath.Join(t.TempDir(), "agent")
	target := filepath.Join(base, "home")
	other := filepath.Join(t.TempDir(), "other")

	for _, dir := range []string{target, other} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	mountTmpfs := func(at string) uint64 {
		t.Helper()

		before, err := mountIDs("tmpfs")
		if err != nil {
			t.Fatal(err)
		}

		if err := unix.Mount("tmpfs", at, "tmpfs", 0, "size=1m"); err != nil {
			t.Fatalf("mount tmpfs at %s: %v", at, err)
		}

		// EINVAL IS A MOUNT THE TEST ALREADY TOOK; anything else is said.
		t.Cleanup(func() {
			if err := unix.Unmount(at, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
				t.Logf("unmount %s: %v", at, err)
			}
		})

		made, err := newIDs(before, "tmpfs")
		if err != nil || len(made) != 1 {
			t.Fatalf("the new mount is %v, %v", made, err)
		}

		return made[0]
	}

	home, elsewhere := mountTmpfs(target), mountTmpfs(other)

	parent, name, err := pinParent(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parent) }()

	// ASKED FOR ANOTHER MOUNT'S ID, IT UNMOUNTS NOTHING.
	if err := unmountPinned(parent, name, []uint64{elsewhere}, "tmpfs"); err == nil {
		t.Fatal("a pinned unmount took a mount it was not asked for")
	}

	// THE ANCESTOR MOVES, AND A PLAIN DIRECTORY TAKES THE TARGET'S PATH: the pinned
	// parent still leads to the real mount, which is the one unmounted.
	if err := os.Rename(base, base+".moved"); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := unmountPinned(parent, name, []uint64{home}, "tmpfs"); err != nil {
		t.Fatalf("unmountPinned: %v", err)
	}

	now, err := mountIDs("tmpfs")
	if err != nil {
		t.Fatal(err)
	}

	_, homeLeft := now[home]
	_, otherLeft := now[elsewhere]

	if homeLeft || !otherLeft {
		t.Errorf("after the unmount the home is mounted %v and the other mount %v; want false and true",
			homeLeft, otherLeft)
	}

	// A BIND OF THE MOUNT KEEPS ITS FILESYSTEM, AND ITS CLIENT, ALIVE: the unmount of
	// the target says so rather than answering that the home is gone.
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}

	again := mountTmpfs(target)
	alias := filepath.Join(t.TempDir(), "alias")

	if err := os.MkdirAll(alias, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount(target, alias, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind %s at %s: %v", target, alias, err)
	}

	t.Cleanup(func() {
		if err := unix.Unmount(alias, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
			t.Logf("unmount %s: %v", alias, err)
		}
	})

	parent2, name2, err := pinParent(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parent2) }()

	err = unmountPinned(parent2, name2, []uint64{again}, "tmpfs")
	if err == nil || !strings.Contains(err.Error(), "1 other mounts of the same filesystem remain") {
		t.Fatalf("a pinned unmount that left a bind of the mount answered %v", err)
	}

	// A COPY IN ANOTHER MOUNT NAMESPACE KEEPS IT ALIVE TOO: a sandbox that cloned its
	// namespace while the home was mounted.
	third := mountTmpfs(target)

	child := exec.CommandContext(t.Context(), "unshare", "-m", "--propagation", "private", "sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatalf("start a process in a namespace of its own: %v", err)
	}

	// KILLED, IT EXITS BY ITS SIGNAL; anything else is said.
	t.Cleanup(func() {
		if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Logf("kill the namespace's process: %v", err)
		}

		var exit *exec.ExitError
		if err := child.Wait(); err != nil && !errors.As(err, &exit) {
			t.Logf("wait for the namespace's process: %v", err)
		}
	})

	own, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}

	// THE CONDITION, WITH A BOUND THAT ONLY FAILS: unshare has made its namespace once
	// its process's link differs from this one's.
	deadline := time.Now().Add(10 * time.Second)

	for {
		ns, err := os.Readlink("/proc/" + strconv.Itoa(child.Process.Pid) + "/ns/mnt")
		if err == nil && ns != own {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the child never entered a namespace of its own: %v", err)
		}

		runtime.Gosched()
	}

	parent3, name3, err := pinParent(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parent3) }()

	err = unmountPinned(parent3, name3, []uint64{third}, "tmpfs")
	if err == nil || !strings.Contains(err.Error(), "other mounts of the same filesystem remain") {
		t.Fatalf("a pinned unmount that left a copy in another namespace answered %v", err)
	}
}
