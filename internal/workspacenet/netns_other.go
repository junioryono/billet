//go:build !linux

package workspacenet

import (
	"context"
	"errors"
	"net"
	"net/netip"
)

// errNoNamespaces says this platform has no network namespaces, so no workspace runs
// on it.
var errNoNamespaces = errors.New("workspacenet: network namespaces are Linux's, and this is not Linux")

// Namespace is a node's handle on one workspace's network namespace; see the Linux
// build. Nothing here can make or open one.
type Namespace struct{}

// Create refuses: there are no network namespaces here.
func Create() (*Namespace, error) { return nil, errNoNamespaces }

// Current refuses: there are no network namespaces here.
func Current() (*Namespace, error) { return nil, errNoNamespaces }

// Open refuses: there are no network namespaces here.
func Open(int) (*Namespace, error) { return nil, errNoNamespaces }

// Path names nothing.
func (*Namespace) Path() string { return "" }

// Inode refuses.
func (*Namespace) Inode() (uint64, error) { return 0, errNoNamespaces }

// Do refuses.
func (*Namespace) Do(func() error) error { return errNoNamespaces }

// Close has nothing to close.
func (*Namespace) Close() error { return nil }

// ListenHome refuses: there are no network namespaces here.
func (*Namespace) ListenHome(context.Context, string, netip.Addr) (net.Listener, error) {
	return nil, errNoNamespaces
}
