package node

import (
	"sync"

	"github.com/junioryono/billet/internal/config"
)

// launchingMemory is the memory of the launches in progress on this node, by lease:
// from just before a lease says launching until the provider has answered for its
// guest (#754). A guest the provider has not returned has touched nothing, so a
// memory reading taken meanwhile cannot include it, and a guarded host's reading
// names it instead. The zero value is ready.
type launchingMemory struct {
	mu     sync.Mutex
	leases map[string]config.ByteSize
}

func (l *launchingMemory) begin(lease string, memory config.ByteSize) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.leases == nil {
		l.leases = make(map[string]config.ByteSize)
	}
	l.leases[lease] = memory
}

func (l *launchingMemory) end(lease string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.leases, lease)
}

func (l *launchingMemory) total() config.ByteSize {
	l.mu.Lock()
	defer l.mu.Unlock()

	var sum config.ByteSize
	for _, m := range l.leases {
		sum += m
	}

	return sum
}

// LaunchingMemory is the memory of the launches in progress on this node, which a
// guarded node's memory reading names because its MemAvailable cannot include them
// yet (#754). Read it BEFORE the host's MemAvailable, so a launch that finishes
// between the two is counted rather than missed.
func (r *Runner) LaunchingMemory() config.ByteSize {
	return r.launchMemory.total()
}
