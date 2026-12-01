package app

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/psi"
)

// hostMeminfoPath is the kernel's memory accounting, which MemAvailable is read
// from.
const hostMeminfoPath = "/proc/meminfo"

// memorySampleBound is the longest one reading's sampling may take: the running
// leases, MemAvailable and pressure describe one moment, and a sampling held up past
// this is dropped for the next.
const memorySampleBound = time.Second

// NodeMemoryGuard is the node's memory guard as its registration states it (#754),
// or nil for a node that is not guarded.
func NodeMemoryGuard(cfg *config.Config) *nodeapi.MemoryGuard {
	g := cfg.Node.MemoryGuard
	if g == nil {
		return nil
	}

	return &nodeapi.MemoryGuard{
		MinAvailableBytes: int64(g.EffectiveMinAvailable()),
		MaxFullPressure:   g.EffectiveMaxFullPressure(),
	}
}

// readHostMemory is the host's MemAvailable in bytes and its memory `full avg10`
// in percent, and false when either cannot be read: a guarded host that cannot
// tell is sold nothing.
func readHostMemory(meminfo, pressure string) (int64, float64, bool) {
	available, ok := readMemAvailable(meminfo)
	if !ok {
		return 0, 0, false
	}

	full, ok := psi.ReadFull(pressure)
	if !ok {
		return 0, 0, false
	}

	return available, full, true
}

// readMemAvailable is /proc/meminfo's MemAvailable, in bytes.
func readMemAvailable(path string) (int64, bool) {
	file, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = file.Close() }()

	lines := bufio.NewScanner(file)
	for lines.Scan() {
		rest, found := strings.CutPrefix(lines.Text(), "MemAvailable:")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, false
		}
		kib, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kib < 0 || kib > (1<<53)/1024 {
			return 0, false
		}

		return kib * 1024, true
	}

	return 0, false
}

// checkNodeMemoryGuard refuses to start a guarded node whose host cannot report its
// memory: the plane would sell it nothing for as long as it ran.
func checkNodeMemoryGuard(cfg *config.Config, meminfo, pressure string) error {
	if cfg.Node.MemoryGuard == nil {
		return nil
	}
	if _, _, ok := readHostMemory(meminfo, pressure); !ok {
		return fmt.Errorf("node.memory_guard is set, but this host's %s or %s cannot be read, so the "+
			"control plane could never sell it anything; leave the guard unset on this host", meminfo, pressure)
	}

	return nil
}

// NodeMemoryGuardLine is what `billet check` says of a guarded node's host now
// (#754), "" for a node that is not guarded, and the start's refusal for a host
// that cannot read its memory.
func NodeMemoryGuardLine(cfg *config.Config) (string, error) {
	return nodeMemoryGuardLine(cfg, hostMeminfoPath, psi.MemoryPath)
}

func nodeMemoryGuardLine(cfg *config.Config, meminfo, pressure string) (string, error) {
	g := cfg.Node.MemoryGuard
	if g == nil {
		return "", nil
	}
	if err := checkNodeMemoryGuard(cfg, meminfo, pressure); err != nil {
		return "", err
	}

	available, full, _ := readHostMemory(meminfo, pressure)
	sell := max(config.ByteSize(available)-g.EffectiveMinAvailable(), 0)
	verdict := "sells up to " + sell.Approx()
	if full > g.EffectiveMaxFullPressure() {
		verdict = "sells nothing while the pressure is above its guard"
	}

	return fmt.Sprintf("guard    %s available, %s kept, memory pressure %.2f%% (guard %.2f%%): %s",
		config.ByteSize(available).Approx(), g.EffectiveMinAvailable(), full, g.EffectiveMaxFullPressure(),
		verdict), nil
}

// runningSource is what names the leases whose guests this node has running; the
// node runtime's runner is one.
type runningSource interface {
	RunningLeases() []string
}

// nodeMemoryReading is one reading of this guarded node's host: the leases whose
// guests it has running, read FIRST, so a guest that starts before MemAvailable is
// read is counted against the reading rather than taken as included in it, then
// MemAvailable and memory pressure. A sampling that took longer than bound is not
// sent: a reading must describe one moment.
func nodeMemoryReading(guests runningSource, meminfo, pressure string, bound time.Duration,
) (nodeapi.MemoryReportRequest, bool) {
	start := time.Now()
	running := guests.RunningLeases()

	available, full, ok := readHostMemory(meminfo, pressure)
	if !ok || time.Since(start) > bound {
		return nodeapi.MemoryReportRequest{}, false
	}

	return nodeapi.MemoryReportRequest{AvailableBytes: available, FullPressure: full, RunningLeases: running}, true
}
