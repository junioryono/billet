//go:build linux

package firecracker

import (
	"os"
	"strconv"
	"strings"
	"testing"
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
