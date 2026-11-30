//go:build linux

package agentguest

import (
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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

	if err := Unmount(t.TempDir()); err != nil {
		t.Errorf("Unmount of a plain directory: %v", err)
	}

	if err := Unmount(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("Unmount of a path that is not there read as unmounted")
	}
}

// THE MOUNT TABLE IS READ BY ID AND TYPE, and a line it cannot read is could-not-tell,
// never a table without the home in it.
func TestTheMountTableIsReadByIDAndType(t *testing.T) {
	t.Parallel()

	ids, err := parseCephMounts([]byte("22 1 0:21 / /proc rw,nosuid shared:5 - proc proc rw\n" +
		"512 29 0:55 /volumes/billet/h0/uuid /home/agent/.claude rw,nosuid,nodev shared:300 - ceph " +
		"billet-home-billet-h0@3ca15a40.homes=/volumes/billet/h0/uuid rw,secret=<hidden>\n" +
		"513 29 0:56 / /mnt/x rw - ceph x rw\n"))
	if err != nil || len(ids) != 2 || !ids[512] || !ids[513] || ids[22] {
		t.Fatalf("ids %v, %v", ids, err)
	}

	for name, line := range map[string]string{
		"no separator": "22 1 0:21 / /proc rw proc proc rw\n",
		"no type":      "22 1 0:21 / /proc rw -\n",
		"no id":        "x 1 0:21 / /proc rw - proc proc rw\n",
	} {
		if _, err := parseCephMounts([]byte(line)); err == nil {
			t.Errorf("%s: read as a table", name)
		}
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
