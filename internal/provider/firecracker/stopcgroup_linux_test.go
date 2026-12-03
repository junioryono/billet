//go:build linux

package firecracker

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// statx's mount id is mountinfo's first field (#1392): the proof of the cgroup2 hierarchy
// compares the two, so a kernel that answered another id would refuse every host.
func TestStatxsMountIDIsMountinfos(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Skipf("no mountinfo: %v", err)
	}

	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) < 5 || fields[4] != "/proc" {
			continue
		}

		want, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}

		got, err := mountIDOf("/proc")
		if err != nil {
			t.Fatalf("mountIDOf(/proc): %v", err)
		}

		if got != want {
			t.Fatalf("statx's mount id of /proc = %d, mountinfo's = %d", got, want)
		}

		return
	}

	t.Skip("/proc is not a mount here")
}

// A JAIL'S CLAIM MAKES ITS CGROUP RECORD EMPTY, AND A STOP WRITES INTO THAT FILE (#1392):
// never a new one, which needs an inode a VMM could have used up on the jail's filesystem.
func TestAStopWritesItsCgroupRecordIntoTheFileItsClaimMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	mark := filepath.Join(j.dir(), hadCgroupFile)

	var before unix.Stat_t
	if err := unix.Lstat(mark, &before); err != nil || before.Size != 0 {
		t.Fatalf("the claim's cgroup record = size %d, %v, want an empty file", before.Size, err)
	}

	if marked, _, err := h.p.cgroupMark(j); err != nil || marked {
		t.Fatalf("an empty cgroup record = marked %t, %v, want no cgroup found", marked, err)
	}

	if err := h.p.markCgroup(j); err != nil {
		t.Fatal(err)
	}

	var after unix.Stat_t
	if err := unix.Lstat(mark, &after); err != nil || after.Ino != before.Ino {
		t.Fatalf("the cgroup record is inode %d after the stop, %v, want the claim's %d", after.Ino, err, before.Ino)
	}

	if marked, sameBoot, err := h.p.cgroupMark(j); err != nil || !marked || !sameBoot {
		t.Fatalf("the written cgroup record = marked %t, this boot %t, %v", marked, sameBoot, err)
	}
}
