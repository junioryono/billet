//go:build !linux

package workspacenet

import (
	"context"
	"net"
)

// ListenDHCP refuses: there are no network namespaces here.
func (*Namespace) ListenDHCP(context.Context, string) (net.PacketConn, error) {
	return nil, errNoNamespaces
}
