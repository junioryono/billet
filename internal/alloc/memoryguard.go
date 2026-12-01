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
//
// A LAUNCH REACHES FURTHER BACK than a purchase: a lease enters launching before
// the node registers its runner and asks the provider for the guest, which then
// boots and starts touching memory, and nothing in the ledger says when the guest
// began. A Firecracker launch measured about 2 s on the reference node, so a reading
// taken two minutes after a launch is trusted to have seen it; one slower than that
// is read as started, and the guard's reserve and pressure are what stand behind
// it. Too long a reach only sells a host less for a while.
const (
	MemoryReportEvery   = 5 * time.Second
	memoryReadingStale  = 6 * MemoryReportEvery
	memoryReadingReach  = 10 * time.Second
	memoryLaunchReach   = 2 * time.Minute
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
	// the reading has not seen, signed: a reserve deficit stays a deficit. fresh is
	// whether there is such a reading at all.
	net   config.ByteSize
	fresh bool
}

// guardRooms is what each guarded host may still be sold in memory, from its newest
// reading: what it had available, less what it must keep, less what the reading may
// not have seen. Zero for a host with no recent reading from its current process,
// or one past its pressure, which is how could-not-tell refuses.
//
// WHAT A READING MAY NOT HAVE SEEN is every open purchase on the host not launched
// yet, whose guest has touched nothing however long ago it was bought, and every one
// bought or launched in the reach before the reading arrived, whose guest may have
// started after the node measured. A launched lease is judged by when it launched,
// not by its phase: a pool runner's stays in launching through its whole job. Read in one statement for the whole fleet, INSIDE THE CALLER'S
// TRANSACTION, as the rest of the fleet's measurement is: a purchase reads it under
// the same writer slot that will write it.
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

	rows, err := state.ReadQueries(tx).ListMemoryNotYetSeen(ctx, ts(now.Add(-memoryReadingStale-memoryLaunchReach)))
	if err != nil {
		return nil, fmt.Errorf("alloc: read what the hosts' memory readings may not have seen: %w", err)
	}

	unseen := make(map[string]config.ByteSize, len(readings))
	for i := range rows {
		row := &rows[i]
		reading, guarded := readings[row.Host]
		if !guarded {
			continue
		}
		if row.Pending != 0 || row.CreatedAt > ts(reading.At.Add(-memoryReadingReach)) ||
			row.LaunchedAt > ts(reading.At.Add(-memoryLaunchReach)) {
			unseen[row.Host] += config.ByteSize(row.Memory)
		}
	}

	for host, reading := range readings {
		g := guards[host]
		net := reading.Available - g.minAvailable - unseen[host]
		room := max(net, 0)
		rooms[host] = guardRoom{room: room, net: net, fresh: true, why: fmt.Sprintf(
			"%s available, %s kept, %s not yet seen by the reading, %s to sell",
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

// boundByGuards caps each guarded host in an empty-fleet model at what it could hold
// once its current work ends: its reading's available, less what it must keep, less
// what the reading has not seen (which is in the available still and will be taken
// before it is freed), plus what its open work is charged, clamped only after the
// sum so a reserve deficit is not forgiven. A host with no fresh, calm reading could
// hold nothing, which is could-not-tell.
func (a *Allocator) boundByGuards(ctx context.Context, tx querier, free *fleet) error {
	guards, err := a.memoryGuards(ctx, tx)
	if err != nil || len(guards) == 0 {
		return err
	}

	rooms, err := a.guardRooms(ctx, tx, guards)
	if err != nil {
		return err
	}

	used, _, err := a.usageByNode(ctx, tx)
	if err != nil {
		return err
	}

	for host, room := range rooms {
		if _, placed := free.memory[host]; !placed {
			continue
		}
		if !room.fresh {
			free.memory[host] = 0

			continue
		}
		free.memory[host] = min(free.memory[host], max(room.net+used[host].Memory, 0))
	}

	return nil
}
