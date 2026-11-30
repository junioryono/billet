//go:build linux

package agentguest

import (
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

	// NOT ROOT, ANOTHER USER'S NAMESPACE MAY BE UNREADABLE, which is could-not-tell.
	if err := Unmount(t.TempDir()); err != nil &&
		(os.Geteuid() == 0 || !strings.Contains(err.Error(), "whether a home is still mounted could not be told")) {
		t.Errorf("Unmount of a plain directory: %v", err)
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

// EVERY MOUNT NAMESPACE IS READ, ONCE: a home's mount copied into a sandbox's
// namespace is found, a process that ended while it was read is passed over, and one
// that cannot be read is could-not-tell.
func TestEveryMountNamespaceIsReadOnce(t *testing.T) {
	t.Parallel()

	proc := t.TempDir()
	write := func(name, body string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(filepath.Join(proc, name)), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(proc, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	const host = "22 1 0:21 / /proc rw - proc proc rw\n"

	write("1/ns/mnt", "")
	write("1/mountinfo", host)
	// THE SAME NAMESPACE, read once: its table is not read again.
	if err := os.MkdirAll(filepath.Join(proc, "2", "ns"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(filepath.Join(proc, "1", "ns", "mnt"), filepath.Join(proc, "2", "ns", "mnt")); err != nil {
		t.Fatal(err)
	}

	write("2/mountinfo", "not a table\n")
	// A SANDBOX'S NAMESPACE holding a copy of the home.
	write("3/ns/mnt", "")
	write("3/mountinfo", host+"600 29 0:70 /volumes/billet/h0/uuid /home/agent rw - ceph x rw\n")
	// A PROCESS THAT ENDED: its namespace link leads nowhere.
	if err := os.MkdirAll(filepath.Join(proc, "4", "ns"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("nowhere", filepath.Join(proc, "4", "ns", "mnt")); err != nil {
		t.Fatal(err)
	}

	write("self/mountinfo", "not a table\n")

	got, err := mountsEverywhere(proc, cephType)
	if err != nil || len(got) != 1 || got[600] != "0:70" {
		t.Fatalf("mounts %v, %v; want mount 600 on 0:70", got, err)
	}

	// UNREADABLE IS COULD-NOT-TELL, never a namespace without the home.
	write("5/ns/mnt", "")

	if err := os.MkdirAll(filepath.Join(proc, "5", "mountinfo"), 0o700); err != nil {
		t.Fatal(err)
	}

	if got, err := mountsEverywhere(proc, cephType); err == nil {
		t.Fatalf("a namespace whose mounts could not be read was passed over: %v", got)
	}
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
