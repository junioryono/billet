package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

const meminfo = `MemTotal:       527952156 kB
MemFree:         3260812 kB
MemAvailable:   297828744 kB
Buffers:         1234567 kB
`

const memoryPressure = "some avg10=0.30 avg60=0.10 avg300=0.05 total=10\nfull avg10=0.12 avg60=0.04 avg300=0.01 total=5\n"

func procFiles(t *testing.T, info, pressure string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	infoPath, pressurePath := filepath.Join(dir, "meminfo"), filepath.Join(dir, "memory")
	for path, body := range map[string]string{infoPath: info, pressurePath: pressure} {
		if body == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return infoPath, pressurePath
}

// A HOST'S MEMORY IS MEMAVAILABLE IN BYTES AND THE MEMORY FILE'S FULL AVG10, and
// either missing or malformed is could-not-tell, never a reading of zero.
func TestAHostsMemoryIsReadFromTheKernelsFiles(t *testing.T) {
	t.Parallel()

	info, pressure := procFiles(t, meminfo, memoryPressure)
	available, full, ok := readHostMemory(info, pressure)
	if !ok || available != 297828744*1024 || full != 0.12 {
		t.Fatalf("read %d bytes at %v%%, %v; want 297828744 KiB at 0.12%%", available, full, ok)
	}

	for _, tc := range []struct{ name, info, pressure string }{
		{"no meminfo", "", memoryPressure},
		{"no pressure file", meminfo, ""},
		{"no MemAvailable", "MemTotal:       527952156 kB\n", memoryPressure},
		{"another unit", "MemAvailable:   297828744 MB\n", memoryPressure},
		{"not a number", "MemAvailable:   lots kB\n", memoryPressure},
		{"no full line", meminfo, "some avg10=0.30 avg60=0.10 avg300=0.05 total=10\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			info, pressure := procFiles(t, tc.info, tc.pressure)
			if _, _, ok := readHostMemory(info, pressure); ok {
				t.Fatal("an unreadable host read as a reading")
			}
		})
	}
}

// A GUARDED NODE WHOSE HOST CANNOT REPORT ITS MEMORY DOES NOT START: the plane
// would sell it nothing for as long as it ran. An unguarded one is not asked.
func TestAGuardedNodeThatCannotReadItsMemoryDoesNotStart(t *testing.T) {
	t.Parallel()

	guarded := &config.Config{Node: &config.NodeConfig{MemoryGuard: &config.MemoryGuard{}}}
	info, pressure := procFiles(t, meminfo, "")
	if err := checkNodeMemoryGuard(guarded, info, pressure); err == nil ||
		!strings.Contains(err.Error(), "node.memory_guard is set") {
		t.Fatalf("a guarded node with no pressure file started: %v", err)
	}

	info, pressure = procFiles(t, meminfo, memoryPressure)
	if err := checkNodeMemoryGuard(guarded, info, pressure); err != nil {
		t.Fatalf("a guarded node that can read its memory was refused: %v", err)
	}

	unguarded := &config.Config{Node: &config.NodeConfig{}}
	if err := checkNodeMemoryGuard(unguarded, filepath.Join(t.TempDir(), "absent"), "absent"); err != nil {
		t.Fatalf("an unguarded node was asked about its memory: %v", err)
	}
	if NodeMemoryGuard(unguarded) != nil {
		t.Fatal("an unguarded node's registration carried a guard")
	}
	if g := NodeMemoryGuard(guarded); g == nil || g.MinAvailableBytes != int64(config.DefaultMemoryGuardMinAvailable) ||
		g.MaxFullPressure != config.DefaultMemoryGuardMaxFullPressure {
		t.Fatalf("a default guard registered as %+v", g)
	}
}

// BILLET CHECK SAYS WHAT A GUARDED HOST READS AND WOULD SELL, and refuses one that
// cannot read its memory, as the node's start does.
func TestTheCheckSaysWhatTheGuardReads(t *testing.T) {
	t.Parallel()

	guarded := &config.Config{Node: &config.NodeConfig{MemoryGuard: &config.MemoryGuard{MinAvailable: 16 * config.GiB}}}
	info, pressure := procFiles(t, meminfo, memoryPressure)
	line, err := nodeMemoryGuardLine(guarded, info, pressure)
	if err != nil || !strings.Contains(line, "16GiB kept") || !strings.Contains(line, "pressure 0.12%") ||
		!strings.Contains(line, "sells up to") {
		t.Fatalf("check said %q, %v", line, err)
	}

	pressured := "full avg10=7.50 avg60=1.00 avg300=1.00 total=1\n"
	info, pressure = procFiles(t, meminfo, pressured)
	if line, err = nodeMemoryGuardLine(guarded, info, pressure); err != nil ||
		!strings.Contains(line, "sells nothing while the pressure is above its guard") {
		t.Fatalf("under pressure the check said %q, %v", line, err)
	}

	info, pressure = procFiles(t, meminfo, "")
	if _, err := nodeMemoryGuardLine(guarded, info, pressure); err == nil {
		t.Fatal("a host that cannot read its pressure passed the check")
	}

	if line, err := nodeMemoryGuardLine(&config.Config{Node: &config.NodeConfig{}}, "absent", "absent"); line != "" ||
		err != nil {
		t.Fatalf("an unguarded node's check said %q, %v", line, err)
	}
}

type fixedRunning []string

func (f fixedRunning) RunningLeases() []string { return f }

// A NODE'S READING NAMES THE LEASES WHOSE GUESTS IT HAS RUNNING, beside MemAvailable
// and pressure, and none when it cannot read its memory or took too long to.
func TestANodesReadingNamesItsRunningGuests(t *testing.T) {
	t.Parallel()

	info, pressure := procFiles(t, meminfo, memoryPressure)
	r, ok := nodeMemoryReading(fixedRunning{"l1", "l2"}, info, pressure, time.Minute)
	if !ok || len(r.RunningLeases) != 2 || r.AvailableBytes != 297828744*1024 || r.FullPressure != 0.12 {
		t.Fatalf("read %+v, %v", r, ok)
	}

	if _, ok := nodeMemoryReading(fixedRunning{}, info, pressure, -time.Nanosecond); ok {
		t.Fatal("a sampling past its bound was sent")
	}

	info, pressure = procFiles(t, meminfo, "")
	if _, ok := nodeMemoryReading(fixedRunning{}, info, pressure, time.Minute); ok {
		t.Fatal("a host that cannot read its pressure sent a reading")
	}
}
