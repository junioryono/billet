package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// edgePreviews is where the edge's previews read their workspace and reach it (ADR-040):
// the ledger for whose a workspace is and which compute runs it, and the node's relay
// channel for the stream.
type edgePreviews struct {
	a     previewLedger
	plane previewStreams
	log   *slog.Logger
	// ports is the ports a workspace lets a preview reach (previewPorts).
	ports func(workspace.Workspace) []uint16
	now   func() time.Time

	mu      sync.Mutex
	bound   map[*previewBound]struct{}
	touched map[string]time.Time
	// writes is the activity writes running beside their requests, which Run joins once
	// closed, under mu, admits no more.
	writes sync.WaitGroup
	closed bool
	// reading holds the one read of the open workspaces running at once, and readers is
	// that read, which Run joins.
	reading chan struct{}
	readers sync.WaitGroup
}

// previewBound is one binding: the workspace, the compute and the ports it was authorised
// on, and what ends it.
type previewBound struct {
	workspace, compute string
	ports              []uint16
	cancel             context.CancelFunc
}

// The binding loop's cadence and how long one read of it may take, how often a preview
// marks its workspace active, and how long that write may take.
const (
	previewBindEvery   = 2 * time.Second
	previewBindRead    = 10 * time.Second
	previewTouchEvery  = time.Minute
	previewTouchBudget = 10 * time.Second
)

// previewLedger is what a preview reads and writes of the ledger (*alloc.Allocator).
type previewLedger interface {
	Workspace(ctx context.Context, id string) (workspace.Workspace, error)
	OpenWorkspaces(ctx context.Context) ([]workspace.Workspace, error)
	WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error)
	RecordWorkspaceActivity(ctx context.Context, id string, at time.Time) error
}

// previewStreams opens a stream on a node's relay channel (*nodeplane.Plane).
type previewStreams interface {
	OpenNodeStream(ctx context.Context, node string, open nodeapi.StreamOpen) (io.ReadWriteCloser, error)
}

var (
	_ previewLedger  = (*alloc.Allocator)(nil)
	_ previewStreams = (*nodeplane.Plane)(nil)
)

func newEdgePreviews(a previewLedger, plane previewStreams, configured *config.WorkspacesConfig,
	log *slog.Logger,
) *edgePreviews {
	p := &edgePreviews{a: a, plane: plane, log: log, now: time.Now, bound: map[*previewBound]struct{}{},
		touched: map[string]time.Time{}, reading: make(chan struct{}, 1)}
	p.ports = func(ws workspace.Workspace) []uint16 { return previewPorts(ws, configured, log) }

	return p
}

// previewPorts is the ports a workspace lets a preview reach: those its recorded network
// names (#976) that server.workspaces.network still names, so a narrowed configuration
// ends a preview at once rather than at the workspace's next launch. A workspace recorded
// with no network, one whose record does not read, and a deployment with no workspaces
// configured offer none: what cannot be read is never everything.
func previewPorts(ws workspace.Workspace, configured *config.WorkspacesConfig, log *slog.Logger) []uint16 {
	if configured == nil || configured.Network == nil {
		return nil
	}

	recorded, err := workspace.ParseNetwork(ws.Network)

	switch {
	case errors.Is(err, workspace.ErrNoNetwork):
		return nil
	case err != nil:
		log.Warn("a workspace's recorded network does not read; it offers no preview", "workspace", ws.ID,
			"error", err)

		return nil
	}

	var ports []uint16

	for _, port := range recorded.PreviewPorts {
		if slices.Contains(configured.Network.PreviewPorts, port) {
			ports = append(ports, port)
		}
	}

	return ports
}

var _ edge.PreviewSource = (*edgePreviews)(nil)

// Target is the workspace id names, as a preview is authorised against it.
func (p *edgePreviews) Target(ctx context.Context, id string) (edge.PreviewTarget, error) {
	if workspace.CheckID(id) != nil {
		return edge.PreviewTarget{}, edge.ErrNoWorkspace
	}

	ws, err := p.a.Workspace(ctx, id)
	switch {
	case errors.Is(err, alloc.ErrWorkspaceNotFound):
		return edge.PreviewTarget{}, edge.ErrNoWorkspace
	case err != nil:
		return edge.PreviewTarget{}, err
	}

	t := edge.PreviewTarget{Workspace: ws.ID, Repository: ws.Repository, OwnerID: ws.OwnerID,
		Compute: ws.CurrentCompute, Ports: p.ports(ws)}

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return t, edge.ErrWorkspaceNotRunning
	}

	return t, nil
}

// Bind is ctx ending also once t's compute is no longer the workspace's, it stops
// running, or the open workspaces can no longer be read (ADR-017: an unknown result
// stops forwarding).
func (p *edgePreviews) Bind(ctx context.Context, t edge.PreviewTarget) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	b := &previewBound{workspace: t.Workspace, compute: t.Compute, ports: slices.Clone(t.Ports), cancel: cancel}

	p.mu.Lock()
	p.bound[b] = struct{}{}
	p.mu.Unlock()

	stop := context.AfterFunc(ctx, func() { p.unbind(b) })

	return ctx, func() {
		stop()
		cancel()
		p.unbind(b)
	}
}

func (p *edgePreviews) unbind(b *previewBound) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.bound, b)
}

// Dial is a stream to port of t's compute, through its node's relay channel.
func (p *edgePreviews) Dial(ctx context.Context, t edge.PreviewTarget, port uint16) (net.Conn, error) {
	c, err := p.a.WorkspaceCompute(ctx, t.Compute)
	if err != nil {
		return nil, err
	}

	stream, err := p.plane.OpenNodeStream(ctx, c.Node, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort,
		Compute: t.Compute, Port: port})
	if err != nil {
		return nil, err
	}

	return &streamConn{ReadWriteCloser: stream}, nil
}

// Used marks a workspace active at most once every previewTouchEvery, so idle warnings see
// a preview in use, from every request it serves rather than every connection it dials.
// The write runs beside the request, bounded, and one that fails is logged: it decides
// nothing.
func (p *edgePreviews) Used(ctx context.Context, t edge.PreviewTarget) {
	now := p.now()

	p.mu.Lock()

	// FORGOTTEN WHEN STALE, so the record holds only workspaces a preview used lately.
	for id, at := range p.touched {
		if now.Sub(at) >= 2*previewTouchEvery {
			delete(p.touched, id)
		}
	}

	// ADMITTED UNDER THE LOCK Run closes, so no write starts after Run has waited for the
	// last.
	due := !p.closed && now.Sub(p.touched[t.Workspace]) >= previewTouchEvery
	if due {
		p.touched[t.Workspace] = now
		p.writes.Add(1)
	}
	p.mu.Unlock()

	if !due {
		return
	}

	go func() {
		defer p.writes.Done()

		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewTouchBudget)
		defer cancel()

		if err := p.a.RecordWorkspaceActivity(ctx, t.Workspace, now); err != nil {
			p.log.Warn("a preview could not mark its workspace active", "workspace", t.Workspace, "error", err)
		}
	}()
}

// Run ends every binding whose workspace moved or stopped, reading the open workspaces
// every previewBindEvery while any binding is held, until ctx ends. A read that fails
// ends every binding: could-not-tell stops forwarding.
func (p *edgePreviews) Run(ctx context.Context) {
	defer func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()

		p.writes.Wait()
		p.readers.Wait()
	}()

	tick := time.NewTicker(previewBindEvery)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		p.mu.Lock()
		held := make([]*previewBound, 0, len(p.bound))
		for b := range p.bound {
			held = append(held, b)
		}
		p.mu.Unlock()

		if len(held) == 0 {
			continue
		}

		open, err := p.readOpen(ctx)
		if err != nil {
			p.log.Warn("the open workspaces could not be read; every preview stream ends", "error", err)

			// EVERY BINDING, those made while the read ran among them: none was watched.
			p.mu.Lock()
			for b := range p.bound {
				b.cancel()
			}
			p.mu.Unlock()

			continue
		}

		running := make(map[string]*workspace.Workspace, len(open))
		for i := range open {
			if ws := &open[i]; ws.State == workspace.StateRunning {
				running[ws.ID] = ws
			}
		}

		// A BINDING ENDS WHEN ITS WORKSPACE MOVES OR STOPS, and when a port it was
		// authorised on is no longer one the workspace lists.
		for _, b := range held {
			ws, ok := running[b.workspace]
			if !ok || ws.CurrentCompute != b.compute || !portsStill(b.ports, p.ports(*ws)) {
				b.cancel()
			}
		}
	}
}

// readOpen is the open workspaces, or an error when the read fails, takes longer than
// previewBindRead, or the last one has not returned. BOUNDED BY ITS OWN CLOCK, not by the
// ledger's answer to a cancelled read, so a ledger that stops answering stops forwarding
// rather than leaving every stream running unwatched; an answer after the bound is
// discarded.
func (p *edgePreviews) readOpen(ctx context.Context) ([]workspace.Workspace, error) {
	select {
	case p.reading <- struct{}{}:
	default:
		return nil, errors.New("the last read of the open workspaces has not returned")
	}

	read, cancel := context.WithTimeout(ctx, previewBindRead)
	defer cancel()

	type answer struct {
		open []workspace.Workspace
		err  error
	}

	got := make(chan answer, 1)

	p.readers.Add(1)

	go func() {
		defer p.readers.Done()

		open, err := p.a.OpenWorkspaces(read)

		// THE SLOT FIRST, so the next tick never finds it taken by a read that answered.
		<-p.reading

		got <- answer{open, err}
	}()

	select {
	case a := <-got:
		// AN ANSWER AT THE BOUND IS NOT ONE WITHIN IT: both may be ready at once, and the
		// deadline's timer may not have run yet, so the clock is asked too.
		deadline, _ := read.Deadline()
		if a.err == nil && (read.Err() != nil || !time.Now().Before(deadline)) {
			return nil, fmt.Errorf("the open workspaces were read only at the bound of %s", previewBindRead)
		}

		return a.open, a.err
	case <-read.Done():
		return nil, fmt.Errorf("the open workspaces were not read in %s: %w", previewBindRead, read.Err())
	}
}

// portsStill says every port a binding was authorised on is still listed.
func portsStill(authorised, listed []uint16) bool {
	for _, port := range authorised {
		if !slices.Contains(listed, port) {
			return false
		}
	}

	return true
}

// streamConn is a relay stream as a connection: what the edge's proxy dials. It has no
// addresses, and its deadlines are its binding's and its grant's, never a timer's.
type streamConn struct{ io.ReadWriteCloser }

func (*streamConn) LocalAddr() net.Addr              { return previewAddr{} }
func (*streamConn) RemoteAddr() net.Addr             { return previewAddr{} }
func (*streamConn) SetDeadline(time.Time) error      { return nil }
func (*streamConn) SetReadDeadline(time.Time) error  { return nil }
func (*streamConn) SetWriteDeadline(time.Time) error { return nil }

// CloseWrite passes a half-close on to the stream, which passes it to the guest.
func (c *streamConn) CloseWrite() error {
	if h, ok := c.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return h.CloseWrite()
	}

	return nil
}

// previewAddr is a relay stream's address: none.
type previewAddr struct{}

func (previewAddr) Network() string { return "relay" }
func (previewAddr) String() string  { return "relay" }
