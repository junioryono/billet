package workspacenet

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/junioryono/billet/internal/config"
)

// The device names a workspace's network uses. The names inside the namespace are its
// own and collide with nothing.
const (
	// LinkPrefix is the host's end of a workspace's veth, named after the index of its
	// guest device; config refuses it to a bridge.
	LinkPrefix = config.WorkspaceLinkPrefix
	// PendingPrefix is the host's end before its ownership is on it (Link.Pending).
	PendingPrefix = config.WorkspacePendingPrefix
	// Uplink is the namespace's end of the veth.
	Uplink = "veth0"
	// MaxLinks is how many workspace veths one host can name: one per guest device
	// index.
	MaxLinks = config.MaxWorkspaceLinks
	// linkBits is each veth's own subnet, a /30: the host's end, the namespace's end.
	// config's, so a range config accepted holds one for every index.
	linkBits = config.WorkspaceLinkBits
)

// Link is one workspace's veth: the host's end and the addresses at both ends.
type Link struct {
	// Host is the host's end, bw-<index>.
	Host string
	// Pending is the host's end until its ownership is on it, bwp-<index>.
	Pending string
	// HostAddr and NamespaceAddr are the two ends' addresses in their /30.
	HostAddr      netip.Prefix
	NamespaceAddr netip.Prefix
}

// LinkFor is the veth of the workspace whose guest device has index, from pool.
//
// DERIVED, NOT ALLOCATED: the index is the guest device's, already claimed for this
// microVM alone, so the name and the /30 need no claim of their own and are found
// again after a crash from the record of that claim.
func LinkFor(pool netip.Prefix, index int) (Link, error) {
	if !pool.IsValid() || !pool.Addr().Is4() || pool.Masked() != pool {
		return Link{}, fmt.Errorf("workspacenet: %s is not an IPv4 range", pool)
	}

	if index < 0 || index >= MaxLinks {
		return Link{}, fmt.Errorf("workspacenet: device index %d is outside [0,%d)", index, MaxLinks)
	}

	// ROOM FOR THIS INDEX'S /30 INSIDE THE RANGE, which config guarantees for every
	// index of a range it accepted and this checks rather than assumes.
	if bits := pool.Bits(); bits > linkBits || index >= 1<<(linkBits-bits) {
		return Link{}, fmt.Errorf("workspacenet: %s holds no /30 for device index %d", pool, index)
	}

	base := pool.Addr().As4()
	n := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	n += uint32(index) << (32 - linkBits)

	at := func(offset uint32) netip.Prefix {
		v := n + offset

		return netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), linkBits)
	}

	return Link{
		Host: LinkPrefix + strconv.Itoa(index), Pending: PendingPrefix + strconv.Itoa(index), HostAddr: at(1),
		NamespaceAddr: at(2),
	}, nil
}

// errNotLink says a name is not one LinkFor gives.
var errNotLink = errors.New("not the host's end of a workspace's veth")

// LinkIndex is the index a host's end of a veth is named after, refusing any name
// LinkFor does not give.
func LinkIndex(name string) (int, error) {
	if len(name) <= len(LinkPrefix) || name[:len(LinkPrefix)] != LinkPrefix {
		return 0, fmt.Errorf("workspacenet: %q: %w", name, errNotLink)
	}

	digits := name[len(LinkPrefix):]

	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 || n >= MaxLinks || strconv.Itoa(n) != digits {
		return 0, fmt.Errorf("workspacenet: %q: %w", name, errNotLink)
	}

	return n, nil
}

// LinkAlias is the alias the host's end of a workspace's veth carries, naming the
// microVM that made it. The kernel keeps it on the device for as long as the device
// exists, and only root in the host's namespace can set it, so a teardown deletes a
// device under the name only when it says this.
func LinkAlias(instance string) string { return "billet:" + instance }
