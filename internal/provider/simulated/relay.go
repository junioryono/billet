package simulated

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"syscall"

	"github.com/junioryono/billet/internal/provider"
)

// What a guest serves, modelled in process for the harness (#511): nothing runs, so a
// guest's terminal and a workspace's preview ports are functions the harness registers on
// the host, each handed one end of an in-memory connection per dial. The contract is not
// weakened for that: a workspace is reached only on a port its spec permits, and only an
// instance this deployment owns is reached at all.

// Serve is what answers one connection to a guest's port.
type Serve func(conn net.Conn)

// guestKey is a port of a guest: a workspace's by its workspace id, which every VMM it
// runs in shares, and any other instance's by its name.
type guestKey struct {
	guest string
	port  int
}

// ServeGuest has what a guest serves on port answered by serve: a workspace's by its
// workspace id, and any other instance's by its instance name. A nil serve stops serving.
func (h *Host) ServeGuest(guest string, port int, serve Serve) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.serving == nil {
		h.serving = map[guestKey]Serve{}
	}

	if serve == nil {
		delete(h.serving, guestKey{guest: guest, port: port})

		return
	}

	h.serving[guestKey{guest: guest, port: port}] = serve
}

var (
	_ provider.GuestDialer     = (*Provider)(nil)
	_ provider.WorkspaceDialer = (*Provider)(nil)
)

// DialGuest connects to a port of a running guest. A guest that serves nothing there is
// provider.ErrNoGuestListener.
func (p *Provider) DialGuest(ctx context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.host.mu.Lock()
	r, ok := p.host.instances[instance]

	var serve Serve
	if ok && r.owner == p.owner {
		serve = p.host.serving[guestKey{guest: guestOf(r), port: port}]
	}
	p.host.mu.Unlock()

	switch {
	case !ok || r.owner != p.owner:
		return nil, fmt.Errorf("simulated: no instance %s of this deployment is running", instance)
	case serve == nil:
		return nil, fmt.Errorf("simulated: %s, port %d: %w", instance, port, provider.ErrNoGuestListener)
	}

	return connect(serve), nil
}

// DialWorkspace connects to one of a running workspace's preview ports, refusing every
// other port and every instance that is not a workspace, as the namespace's rules would.
func (p *Provider) DialWorkspace(ctx context.Context, instance string, port uint16) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.host.mu.Lock()
	r, ok := p.host.instances[instance]

	var serve Serve
	if ok && r.owner == p.owner {
		serve = p.host.serving[guestKey{guest: r.workspace, port: int(port)}]
	}
	p.host.mu.Unlock()

	switch {
	case !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace:
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrNotWorkspace, instance)
	case port == 0 || !slices.Contains(r.previews, port):
		return nil, fmt.Errorf("simulated: %w: %s, port %d", provider.ErrPortNotPermitted, instance, port)
	case serve == nil:
		return nil, fmt.Errorf("simulated: %s, port %d: %w", instance, port, syscall.ECONNREFUSED)
	}

	return connect(serve), nil
}

// guestOf is the key a guest's ports are registered under.
func guestOf(r *record) string {
	if r.workload == provider.WorkloadWorkspace {
		return r.workspace
	}

	return r.name
}

// connect hands serve one end of a new connection and answers the other.
func connect(serve Serve) net.Conn {
	near, far := net.Pipe()

	go func() {
		defer far.Close()

		serve(far)
	}()

	return near
}
