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
// bought on it since the reading. Zero for a host with no recent reading or one
// past its pressure, which is how could-not-tell refuses.
//
// INSIDE THE PURCHASE'S TRANSACTION, as the rest of the fleet's measurement is:
// the purchases since the reading are read under the same writer slot that will
// write this one.
func (a *Allocator) guardedMemory(ctx context.Context, tx querier, n nodeRow) (config.ByteSize, error) {
	if a.memory == nil {
		return 0, nil
	}

	reading, ok := a.memory.MemoryReading(n.name, n.incarnation)
	now := a.now()
	if !ok || now.Sub(reading.At) > memoryReadingStale ||
		reading.FullPressure*memoryPressureScale > float64(n.guard.maxFullCenti) {
		return 0, nil
	}

	since, err := state.ReadQueries(tx).MemoryChargedOnNodeSince(ctx, ledgerdb.MemoryChargedOnNodeSinceParams{
		Host:  sql.NullString{String: n.name, Valid: true},
		Since: ts(reading.At.Add(-memoryReadingReach)),
	})
	if err != nil {
		return 0, fmt.Errorf("alloc: read what was bought on %s since its memory reading: %w", n.name, err)
	}

	room := reading.Available - n.guard.minAvailable - config.ByteSize(since)

	return max(room, 0), nil
}

// guardCenti is a pressure in percent as the ledger keeps it, in hundredths.
func guardCenti(percent float64) int64 {
	return int64(math.Round(percent * memoryPressureScale))
}

// nodeGuard is a node row's memory guard; minAvailable zero is "not guarded".
type nodeGuard struct {
	minAvailable config.ByteSize
	maxFullCenti int64
}

func (g nodeGuard) guarded() bool { return g.minAvailable > 0 }
