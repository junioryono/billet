package alloc

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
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
	// Running is the leases whose guests the node had running when it measured,
	// snapshotted before MemAvailable: the only open charges a reading is taken to
	// include. Every other open charge on the host is counted against it.
	Running map[string]bool
	// At is when the plane received it, on the plane's own clock.
	At time.Time
}

// MemoryReadings is where the allocator asks a guarded host's newest reading. The
// node plane implements it from the reports it receives and keeps none durable: a
// plane that has none (it restarted, or the node has not reported yet) answers
// false, and the host has no memory to sell until it has one.
type MemoryReadings interface {
	MemoryReading(node, incarnation string) (MemoryReading, bool)
}

// How old a guarded host's reading may be: a node reports every MemoryReportEvery.
const (
	MemoryReportEvery   = 5 * time.Second
	memoryReadingStale  = 6 * MemoryReportEvery
	memoryPressureScale = 100
)

// WithMemoryReadings installs where guarded hosts' readings are asked. Without
// it every guarded host has no memory to sell, which is could-not-tell.
func WithMemoryReadings(r MemoryReadings) Option {
	return func(a *Allocator) { a.memory = r }
}

// guardRoom is what one guarded host may still be sold in memory, and what held
// it, in words for a refusal.
type guardRoom struct {
	room config.ByteSize
	why  string
	// net is the reading's MemAvailable less what the host must keep and less what
	// the reading does not include, signed: a reserve deficit stays a deficit. fresh
	// is whether there is such a reading at all.
	net   config.ByteSize
	fresh bool
}

// guardRooms is what each guarded host may still be sold in memory, from its newest
// reading: what it had available, less what it must keep, less every open charge on
// it the reading does not include. Zero for a host with no recent reading from its
// current process, or one past its pressure, which is how could-not-tell refuses.
//
// A READING INCLUDES ONLY WHAT THE NODE PROVES IT DOES. The node names the leases
// whose guests it had running when it measured, snapshotted before MemAvailable;
// every other open charge on the host counts against the reading: a purchase not
// launched yet, a launch in progress, compute in custody or adopted after a restart
// the node has not named, anything bought after the snapshot, and every workspace
// compute, which the node does not name, so a guarded host running workspaces is
// sold less than it could be rather than more.
//
// WHAT IT DOES NOT CLAIM: a named guest that later touches more of the memory it was
// charged takes from the host after the reading. That is what min_available and the
// pressure guard stand behind (#758: a smaller charge is safe only with the balloon,
// #753, and this guard together).
//
// Read in one statement for the guarded hosts, INSIDE THE CALLER'S TRANSACTION, as
// the rest of the fleet's measurement is.
func (a *Allocator) guardRooms(ctx context.Context, tx querier, guards map[string]nodeGuard,
) (map[string]guardRoom, error) {
	rooms := make(map[string]guardRoom, len(guards))
	if len(guards) == 0 {
		return rooms, nil
	}

	now := a.now()
	readings := make(map[string]MemoryReading, len(guards))
	for host, g := range guards {
		var reading MemoryReading
		ok := false
		if a.memory != nil {
			reading, ok = a.memory.MemoryReading(host, g.incarnation)
		}
		switch age := now.Sub(reading.At); {
		case !ok:
			rooms[host] = guardRoom{why: "no memory reading from its current process"}
		case age > memoryReadingStale:
			rooms[host] = guardRoom{why: fmt.Sprintf("its newest memory reading is %s old", age.Round(time.Second))}
		case reading.FullPressure*memoryPressureScale > float64(g.maxFullCenti):
			rooms[host] = guardRoom{why: fmt.Sprintf("memory pressure %.2f%% is above its guard's %.2f%%",
				reading.FullPressure, float64(g.maxFullCenti)/memoryPressureScale)}
		default:
			readings[host] = reading
		}
	}
	if len(readings) == 0 {
		return rooms, nil
	}

	rows, err := state.ReadQueries(tx).ListGuardedCharges(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: read the open charges on the guarded hosts: %w", err)
	}

	unseen := make(map[string]config.ByteSize, len(readings))
	for i := range rows {
		row := &rows[i]
		reading, fresh := readings[row.Host]
		if fresh && (row.Workspace != 0 || !reading.Running[row.ID]) {
			unseen[row.Host] += config.ByteSize(row.Memory)
		}
	}

	for host, reading := range readings {
		g := guards[host]
		net := reading.Available - g.minAvailable - unseen[host]
		room := max(net, 0)
		rooms[host] = guardRoom{room: room, net: net, fresh: true, why: fmt.Sprintf(
			"%s available, %s kept, %s charged that the reading does not include, %s to sell",
			reading.Available, g.minAvailable, unseen[host], room)}
	}

	return rooms, nil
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

// guardCenti is a pressure in percent as the ledger keeps it, in hundredths, rounded
// DOWN: a limit finer than a hundredth is kept at or below what was written, never
// above it.
func guardCenti(percent float64) int64 {
	return int64(math.Floor(percent * memoryPressureScale))
}

// nodeGuard is a guarded node row's memory guard, and the process its registration
// named, which a reading must come from.
type nodeGuard struct {
	incarnation  string
	minAvailable config.ByteSize
	maxFullCenti int64
}

// guardBounds is what each guarded host could hold in an empty-fleet model once its
// current work ends: its reading's available, less what it must keep, less the
// charges the reading does not include (taken before they are freed), plus what its
// open work is charged, clamped only after the sum so a reserve deficit is not
// forgiven; zero for a host with no fresh, calm reading. Empty when no host is guarded.
// Read once per model, never once per tier.
func (a *Allocator) guardBounds(ctx context.Context, tx querier, guards map[string]nodeGuard,
) (map[string]config.ByteSize, error) {
	if len(guards) == 0 {
		return map[string]config.ByteSize{}, nil
	}

	rooms, err := a.guardRooms(ctx, tx, guards)
	if err != nil {
		return nil, err
	}

	used, _, err := a.usageByNode(ctx, tx)
	if err != nil {
		return nil, err
	}

	bounds := make(map[string]config.ByteSize, len(rooms))
	for host, room := range rooms {
		if !room.fresh {
			bounds[host] = 0

			continue
		}
		bounds[host] = max(room.net+used[host].Memory, 0)
	}

	return bounds, nil
}
