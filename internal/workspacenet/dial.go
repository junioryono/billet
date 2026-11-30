package workspacenet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

// Dial opens a TCP connection to to from a socket made inside the namespace: the one way
// a connection reaches a workspace's guest. The namespace's rules admit it only to a
// preview port, so the caller's own check of the port is not the only one.
func (n *Namespace) Dial(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
	var conn net.Conn

	err := n.Do(func() error {
		var err error

		// THE SOCKET IS MADE ON THIS THREAD, IN THE NAMESPACE, and stays the
		// namespace's: the connect that follows may finish on any thread.
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp4", to.String())

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("workspacenet: connect to %s in the workspace's namespace: %w", to, err)
	}

	return conn, nil
}
