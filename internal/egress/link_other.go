//go:build !linux

package egress

import (
	"fmt"
	"net"
)

// linkByName asks for iface among this machine's interfaces: no network namespace is
// owned here (errNoNamespace), so nothing is taken off for it.
func linkByName(iface string) (bool, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false, fmt.Errorf("egress: list this machine's interfaces: %w", err)
	}

	for _, i := range ifaces {
		if i.Name == iface {
			return true, nil
		}
	}

	return false, nil
}
