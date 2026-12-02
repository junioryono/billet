//go:build linux

package workspacenet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// ListenHome opens the listener a workspace's tunnel to its EFS home serves (#1178): made
// inside the namespace, bound to the guest's device and its gateway's HomePort, so only
// that guest reaches it, and only once the namespace's rules admit it (Binding.Home).
func (n *Namespace) ListenHome(ctx context.Context, device string, gateway netip.Addr) (net.Listener, error) {
	if !ifaceRe.MatchString(device) {
		return nil, fmt.Errorf("workspacenet: %q cannot name a guest's device", device)
	}

	if !gateway.Is4() {
		return nil, fmt.Errorf("workspacenet: %s is not an IPv4 gateway", gateway)
	}

	var ln net.Listener

	err := n.Do(func() error {
		lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
			var opErr error

			if err := raw.Control(func(fd uintptr) { opErr = unix.BindToDevice(int(fd), device) }); err != nil {
				return err
			}

			return opErr
		}}

		var err error

		// THE SOCKET IS MADE ON THIS THREAD, IN THE NAMESPACE, and stays the namespace's.
		ln, err = lc.Listen(ctx, "tcp4", net.JoinHostPort(gateway.String(), strconv.Itoa(HomePort)))

		return err
	})
	if err != nil {
		// A LISTENER MADE BEFORE THE THREAD FAILED TO RETURN is closed, never left bound.
		if ln != nil {
			_ = ln.Close()
		}

		return nil, fmt.Errorf("workspacenet: listen for the guest's home on %s: %w", device, err)
	}

	return ln, nil
}
