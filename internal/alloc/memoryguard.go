package alloc

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// NodeMemoryGuard is what a node's memory guard holds its purchases to (#754), as
// its registration said, or the zero value for a node that is not guarded.
type NodeMemoryGuard struct {
	// MinAvailable is what the host must keep available after a purchase; zero
	// is "not guarded".
	MinAvailable config.ByteSize
	// MaxFullPressure is the memory `full avg10`, in percent, above which the host
	// buys nothing.
	MaxFullPressure float64
}

// MemoryReading is one report of a guarded host's memory, as the control plane
// received it.
type MemoryReading struct {
	// Available is the kernel's MemAvailable, and FullPressure its memory
	// `full avg10` in percent.
	Available    config.ByteSize
	FullPressure float64
	// At is when the plane received it, on the plane's own clock, the clock lease
	// purchases are written on.
	At time.Time
}

// MemoryReadings is where the allocator asks a guarded host's newest reading. The
// node plane implements it from the reports it receives and keeps none durable: a
// plane that has none (it restarted, or the node has not reported yet) answers
// false, and the host has no memory to sell until it has one.
type MemoryReadings interface {
	MemoryReading(node, incarnation string) (MemoryReading, bool)
}

// How old a guarded host's reading may be, and how far before its receipt a
// purchase is counted as one the reading may not have seen: a node reports every
// MemoryReportEvery, and a report in flight for up to its call's bound may have
// been measured before a purchase the plane wrote while it travelled.
const (
	MemoryReportEvery   = 5 * time.Second
	memoryReadingStale  = 6 * MemoryReportEvery
	memoryReadingReach  = 10 * time.Second
	memoryPressureScale = 100
)

// WithMemoryReadings installs where guarded hosts' readings are asked. Without
// it every guarded host has no memory to sell, which is could-not-tell.
func WithMemoryReadings(r MemoryReadings) Option {
	return func(a *Allocator) { a.memory = r }
}

// guardedMemory is what a guarded host may still be sold in memory, from its
// newest reading: what it had available, less what it must keep, less what was
// bought on it since the reading; and what held it, in words for a refusal. Zero
// for a host with no recent reading from its current process, or one past its
// pressure, which is how could-not-tell refuses.
//
// INSIDE THE PURCHASE'S TRANSACTION, as the rest of the fleet's measurement is:
// the purchases since the reading are read under the same writer slot that will
// write this one.
func (a *Allocator) guardedMemory(ctx context.Context, tx querier, host string, g nodeGuard,
) (config.ByteSize, string, error) {
	var reading MemoryReading
	ok := false
	if a.memory != nil {
		reading, ok = a.memory.MemoryReading(host, g.incarnation)
	}
	switch age := a.now().Sub(reading.At); {
	case !ok:
		return 0, "no memory reading from its current process", nil
	case age > memoryReadingStale:
		return 0, fmt.Sprintf("its newest memory reading is %s old", age.Round(time.Second)), nil
	case reading.FullPressure*memoryPressureScale > float64(g.maxFullCenti):
		return 0, fmt.Sprintf("memory pressure %.2f%% is above its guard's %.2f%%", reading.FullPressure,
			float64(g.maxFullCenti)/memoryPressureScale), nil
	}

	since, err := state.ReadQueries(tx).MemoryChargedOnNodeSince(ctx, ledgerdb.MemoryChargedOnNodeSinceParams{
		Host:  sql.NullString{String: host, Valid: true},
		Since: ts(reading.At.Add(-memoryReadingReach)),
	})
	if err != nil {
		return 0, "", fmt.Errorf("alloc: read what was bought on %s since its memory reading: %w", host, err)
	}

	room := max(reading.Available-g.minAvailable-config.ByteSize(since), 0)

	return room, fmt.Sprintf("%s available, %s kept, %s bought since the reading, %s to sell",
		reading.Available, g.minAvailable, config.ByteSize(since), room), nil
}

// memoryGuards is each placeable guarded host's guard, by name.
func (a *Allocator) memoryGuards(ctx context.Context, tx querier) (map[string]nodeGuard, error) {
	rows, err := state.ReadQueries(tx).ListGuardedNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the hosts with a memory guard: %w", err)
	}

	guards := make(map[string]nodeGuard, len(rows))
	for _, row := range rows {
		guards[row.Name] = nodeGuard{
			incarnation:  row.Incarnation,
			minAvailable: config.ByteSize(row.MemoryGuardMinAvailable),
			maxFullCenti: row.MemoryGuardMaxFullCenti,
		}
	}

	return guards, nil
}

// guardCenti is a pressure in percent as the ledger keeps it, in hundredths.
func guardCenti(percent float64) int64 {
	return int64(math.Round(percent * memoryPressureScale))
}

// nodeGuard is a guarded node row's memory guard, and the process its registration
// named, which a reading must come from.
type nodeGuard struct {
	incarnation  string
	minAvailable config.ByteSize
	maxFullCenti int64
}
