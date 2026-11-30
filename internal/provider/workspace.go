package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
)

// WorkspaceSpec asks for a guest in a network namespace of its own (ADR-017, #510):
// the golden's address behind a veth and NAT, its egress the spec's allowlist, and
// no inbound connection but one the node opens from inside that namespace, to one of
// PreviewPorts.
//
// ONLY FIRECRACKER RUNS ONE, and only as a restore of a golden on a trusted tier
// with a listed policy: every other backend refuses a spec that sets it, because a
// backend that ignored it would run a workspace on a shared network.
type WorkspaceSpec struct {
	// PreviewPorts are the guest's TCP ports a relay may open a connection to. Empty
	// admits none.
	PreviewPorts []uint16
}

// maxPreviewPorts bounds a workspace's preview ports, which are rendered into a rule.
const maxPreviewPorts = 64

// Check refuses preview ports a rule could not hold: port zero, a repeat, or more
// than 64 of them.
func (w WorkspaceSpec) Check() error {
	if len(w.PreviewPorts) > maxPreviewPorts {
		return fmt.Errorf("a workspace names %d preview ports, more than %d", len(w.PreviewPorts),
			maxPreviewPorts)
	}

	for i, port := range w.PreviewPorts {
		if port == 0 {
			return errors.New("a workspace names preview port 0")
		}

		if slices.Contains(w.PreviewPorts[:i], port) {
			return fmt.Errorf("a workspace names preview port %d twice", port)
		}
	}

	return nil
}

// Permits reports whether port is one of the preview ports.
func (w WorkspaceSpec) Permits(port uint16) bool {
	return port != 0 && slices.Contains(w.PreviewPorts, port)
}

// ErrPortNotPermitted says a dial named a port the workspace does not permit.
var ErrPortNotPermitted = errors.New("provider: the workspace does not permit a connection to that port")

// ErrNotWorkspace says the instance a dial named runs on no namespace of its own.
var ErrNotWorkspace = errors.New("provider: the instance is not a workspace")

// ErrWorkspaceNotReady says the instance is a workspace whose guest could not be proved
// running behind its rules yet: not a "no", and asked again later.
var ErrWorkspaceNotReady = errors.New("provider: the workspace is not running yet")

// WorkspaceDialer is a backend that can open a connection to a workspace's guest,
// the only way one is opened: the socket is made inside the workspace's own network
// namespace, to a preview port, and nothing on the host or beyond it can reach the
// guest otherwise. What it returns carries the guest's bytes, which nothing on the
// host reads.
type WorkspaceDialer interface {
	DialWorkspace(ctx context.Context, instance string, port uint16) (net.Conn, error)
}

// WorkspaceKeeper is a backend that serves what a running workspace's namespace
// needs from the node process (its guest's DHCP), and is given what List found after
// a restart so it can serve again what an earlier process did.
//
// AN OPTIONAL CAPABILITY THAT CARRIES NO SAFETY INVARIANT: what it serves is the
// guest's address, which a guest goes on holding for its lease's time without it,
// and the namespace's rules hold whether or not it runs.
type WorkspaceKeeper interface {
	KeepWorkspaces(ctx context.Context, running []*Instance)
}
