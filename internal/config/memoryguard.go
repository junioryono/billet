package config

import (
	"errors"
	"fmt"
	"math"
)

// MemoryGuard holds a node's purchases to the memory its host has available now
// (#754), beside what its leases charge. Absent, the host is not guarded and buys
// as it always did: guarding changes what billet can do safely, an operator's
// smaller tier memory or a max_memory above the machine, never what a deployment
// that did not ask does.
//
// THE PLANE ASKS THE HOST, NOT THE CHARGES. The node reports the kernel's
// MemAvailable and memory pressure every few seconds; a purchase on the host
// leaves it at least MinAvailable, and none is made while the pressure is above
// MaxFullPressure, or while the plane has no recent reading from it, which is
// could-not-tell and refuses. Unlike reserve_memory (#755), a fixed amount taken
// off what the node offers, this reads what the host has at the moment.
type MemoryGuard struct {
	// MinAvailable is what the host must keep available after a purchase.
	MinAvailable ByteSize `yaml:"min_available,omitempty"`
	// MaxFullPressure is the memory pressure, the kernel's `full avg10` in percent
	// (every task wanting memory stalled for that share of ten seconds), above which
	// the host buys nothing. A pointer, so an absent value takes the default and
	// a written one is held to its range.
	MaxFullPressure *float64 `yaml:"max_full_pressure,omitempty"`
}

// The guard's defaults: room for the host's own page cache and daemons, and a
// pressure at which the host is already reclaiming hard.
const (
	DefaultMemoryGuardMinAvailable    = 8 * GiB
	DefaultMemoryGuardMaxFullPressure = 5.0
)

// EffectiveMinAvailable is MinAvailable, or its default.
func (g *MemoryGuard) EffectiveMinAvailable() ByteSize {
	if g == nil || g.MinAvailable == 0 {
		return DefaultMemoryGuardMinAvailable
	}

	return g.MinAvailable
}

// EffectiveMaxFullPressure is MaxFullPressure, or its default.
func (g *MemoryGuard) EffectiveMaxFullPressure() float64 {
	if g == nil || g.MaxFullPressure == nil {
		return DefaultMemoryGuardMaxFullPressure
	}

	return *g.MaxFullPressure
}

// checkMemoryGuard refuses a guard on a host whose guests do not run on it, and a
// pressure outside what the kernel reports.
func (n *NodeConfig) checkMemoryGuard() []error {
	g := n.MemoryGuard
	if g == nil {
		return nil
	}

	var errs []error
	if !n.Provider.RunsOnHost() {
		errs = append(errs, fmt.Errorf("node.memory_guard is set, but with node.provider %s the guests do not "+
			"run on this host, so its memory says nothing about them; leave it unset", n.Provider))
	}
	if p := g.MaxFullPressure; p != nil && (math.IsNaN(*p) || *p <= 0 || *p > 100) {
		errs = append(errs, errors.New("node.memory_guard.max_full_pressure must be above 0 and at most 100: "+
			"it is a percentage of time, and at 0 every reading would refuse"))
	}
	if n.MaxMemory > 0 && g.EffectiveMinAvailable() >= n.MaxMemory {
		errs = append(errs, fmt.Errorf("node.memory_guard.min_available %s is not less than node.max_memory %s, "+
			"so this host could never buy", g.EffectiveMinAvailable(), n.MaxMemory))
	}

	return errs
}
