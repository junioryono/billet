//go:build !linux

package workspacenet

import "net"

// ListenDHCP refuses: there are no network namespaces here.
func (*Namespace) ListenDHCP(string) (net.PacketConn, error) { return nil, errNoNamespaces }
