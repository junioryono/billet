//go:build linux

package workspacenet

import (
	"context"
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// ListenDHCP opens the namespace's DHCP server socket on the guest's device: bound to
// it, so it hears and answers only that device, and allowed to broadcast, since a guest
// discovering has no address to be sent to.
func (n *Namespace) ListenDHCP(ctx context.Context, device string) (net.PacketConn, error) {
	if !ifaceRe.MatchString(device) {
		return nil, fmt.Errorf("workspacenet: %q cannot name a guest's device", device)
	}

	var conn net.PacketConn

	err := n.Do(func() error {
		lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
			var opErr error

			if err := raw.Control(func(fd uintptr) {
				for _, set := range []func() error{
					func() error { return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1) },
					func() error { return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BROADCAST, 1) },
					func() error { return unix.BindToDevice(int(fd), device) },
				} {
					if opErr = set(); opErr != nil {
						return
					}
				}
			}); err != nil {
				return err
			}

			return opErr
		}}

		var err error

		conn, err = lc.ListenPacket(ctx, "udp4", fmt.Sprintf("0.0.0.0:%d", serverPort))

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("workspacenet: listen for the guest's DHCP on %s: %w", device, err)
	}

	return conn, nil
}
