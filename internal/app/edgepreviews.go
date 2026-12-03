package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// edgePreviews is where the edge's previews read their workspace and reach it (ADR-040):
// the ledger for whose a workspace is and which compute runs it, and the node's relay
// channel for the stream.
type edgePreviews struct {
	a     previewLedger
	plane previewStreams
	// ops decides how a person reaches a workspace they do not own (#1322); nil reaches
	// none but their own.
	ops *api.WorkspaceOps
	log *slog.Logger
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
// on, whom for and on what (#1322), and what ends it.
type previewBound struct {
	workspace, compute string
	ports              []uint16
	access             api.Access
	attach             bool
	cancel             context.CancelCauseFunc
}

// shared says the binding stands on a share, which the loop holds it to.
func (b *previewBound) shared() bool { return !b.access.Owner() }

// action is what the binding was opened to do.
func (b *previewBound) action() workspace.Action {
	if b.attach {
		return workspace.ActionAttach
	}

	return workspace.ActionView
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
	OpenWorkspaceShares(ctx context.Context) (map[string][]workspace.Share, error)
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

// Target is the workspace id names, as g's person may preview it: their own, or one a
// share gives them, its grantee proved through GitHub by the API's decision (#1322).
func (p *edgePreviews) Target(ctx context.Context, id string, g *webauth.Grant) (edge.PreviewTarget, error) {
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

	// THE OWNER BY GITHUB'S ID, from the ledger alone, as before any share; anyone else
	// only as the API decides, which asks GitHub about them.
	person, named := g.Principal.GitHubID()

	switch {
	case named && ws.OwnerID > 0 && person == ws.OwnerID:
		t.Person, t.Basis = person, edge.BasisOwner
	case named && p.ops != nil:
		a, refused := p.ops.Access(ctx, g, id, workspace.ActionView)

		switch {
		case api.Unasked(refused):
			return edge.PreviewTarget{}, edge.ErrUnasked
		case refused != nil && (refused.Status == http.StatusNotFound || refused.Status == http.StatusForbidden ||
			refused.Status == http.StatusNotImplemented):
			return edge.PreviewTarget{}, edge.ErrNoWorkspace
		case refused != nil:
			return edge.PreviewTarget{}, fmt.Errorf("whether a person may preview workspace %s could not be told: %s",
				id, refused.Message)
		}

		// THE WORKSPACE AS THE DECISION READ IT, after its proof: its compute and ports are
		// what the binding is held to, never a read from before GitHub was asked.
		ws = a.Workspace
		t = edge.PreviewTarget{Workspace: ws.ID, Repository: ws.Repository, OwnerID: ws.OwnerID,
			Compute: ws.CurrentCompute, Ports: p.ports(ws), Person: a.Person, Basis: a.Basis,
			ShareVia: string(a.Via), ShareVersion: a.Version, ProvedWriter: a.ProvedWriter}
	}

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return t, edge.ErrWorkspaceNotRunning
	}

	return t, nil
}

// Retarget is t's workspace as g's person may still preview it on the very grant t was
// opened on, its grantee proved again by the API's decision (#1322); the owner's binding
// is the owner's.
func (p *edgePreviews) Retarget(ctx context.Context, t edge.PreviewTarget, g *webauth.Grant,
) (edge.PreviewTarget, error) {
	if t.Basis == edge.BasisOwner || p.ops == nil {
		return p.Target(ctx, t.Workspace, g)
	}

	a, refused := p.ops.AccessOn(ctx, g, t.Workspace, workspace.ActionView, workspace.GranteeKind(t.ShareVia),
		t.ShareVersion)

	switch {
	case api.Unasked(refused):
		return edge.PreviewTarget{}, edge.ErrUnasked
	case refused != nil && (refused.Status == http.StatusNotFound || refused.Status == http.StatusForbidden ||
		refused.Status == http.StatusNotImplemented):
		return edge.PreviewTarget{}, edge.ErrNoWorkspace
	case refused != nil:
		return edge.PreviewTarget{}, fmt.Errorf("whether a person may still preview workspace %s could not be told: %s",
			t.Workspace, refused.Message)
	}

	ws := a.Workspace
	out := edge.PreviewTarget{Workspace: ws.ID, Repository: ws.Repository, OwnerID: ws.OwnerID,
		Compute: ws.CurrentCompute, Ports: p.ports(ws), Person: a.Person, Basis: a.Basis,
		ShareVia: string(a.Via), ShareVersion: a.Version, ProvedWriter: a.ProvedWriter}

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return out, edge.ErrWorkspaceNotRunning
	}

	return out, nil
}

// Bind is ctx ending also once t's compute is no longer the workspace's, it stops
// running, or the open workspaces can no longer be read (ADR-017: an unknown result
// stops forwarding).
func (p *edgePreviews) Bind(ctx context.Context, t edge.PreviewTarget) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	b := &previewBound{workspace: t.Workspace, compute: t.Compute, ports: slices.Clone(t.Ports), cancel: cancel,
		access: api.Access{Person: t.Person, Basis: t.Basis, Via: workspace.GranteeKind(t.ShareVia),
			Version: t.ShareVersion, ProvedWriter: t.ProvedWriter}, attach: t.Attach}

	// A BINDING THAT NAMES NO BASIS BILLET KNOWS is judged as a share's that gives nothing,
	// whatever grant it names, so the next pass ends it: only a target saying it is the
	// owner's is exempt from the shares, and only a role's names a grant.
	switch workspace.Role(b.access.Basis) {
	case workspace.RoleViewer, workspace.RoleCollaborator:
	default:
		if !b.access.Owner() {
			b.access.Basis, b.access.Via, b.access.Version = "unknown", "", ""
		}
	}

	p.mu.Lock()
	p.bound[b] = struct{}{}
	p.mu.Unlock()

	stop := context.AfterFunc(ctx, func() { p.unbind(b) })

	return ctx, func() {
		stop()
		cancel(nil)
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

		// A SHARE'S BINDINGS ARE HELD TO THE SHARES (#1322), read beside the workspaces, in
		// the same bound, only while one is held: a share revoked, or narrowed below what a
		// binding was opened for, ends it with its cause.
		open, shares, err := p.readOpen(ctx, slices.ContainsFunc(held, (*previewBound).shared))
		if err != nil {
			// EVERY BINDING, those made while the read ran among them: none was watched. Ended
			// before it is said, so nothing the log waits on holds a binding open.
			p.cancelAll()

			p.log.Warn("the open workspaces could not be read; every preview stream ends", "error", err)

			continue
		}

		running := make(map[string]*workspace.Workspace, len(open))
		opened := make(map[string]bool, len(open))

		for i := range open {
			opened[open[i].ID] = true

			if ws := &open[i]; ws.State == workspace.StateRunning {
				running[ws.ID] = ws
			}
		}

		// A BINDING ENDS WHEN ITS WORKSPACE MOVES OR STOPS, and when a port it was
		// authorised on is no longer one the workspace lists.
		for _, b := range held {
			ws, ok := running[b.workspace]

			// A GRANT SEEN GONE FROM A WORKSPACE STILL OPEN COMES FIRST, whatever else moved: a
			// terminal is told its authorisation ended, not that its workspace moved and may be
			// joined again. A workspace no longer open holds no shares to read, and is gone.
			switch {
			case b.shared() && opened[b.workspace] && !b.access.Holds(shares[b.workspace], b.action()):
				b.cancel(edge.ErrAccessRevoked)
			case !ok || ws.CurrentCompute != b.compute || !portsStill(b.ports, p.ports(*ws)):
				b.cancel(nil)
			}
		}
	}
}

// cancelAll ends every binding held, those made meanwhile included: a share's as its
// authorisation that could not be told (a terminal closing 4401), an owner's as its
// compute that could not be (4409).
func (p *edgePreviews) cancelAll() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for b := range p.bound {
		if b.shared() {
			b.cancel(edge.ErrAccessRevoked)

			continue
		}

		b.cancel(nil)
	}
}

// readOpen is the open workspaces, and with shares their shares, read as one in one bound,
// or an error when either read fails, takes longer than previewBindRead, or the last one
// has not returned. BOUNDED BY ITS OWN CLOCK, not by the ledger's answer to a cancelled
// read, so a ledger that stops answering stops forwarding rather than leaving every stream
// running unwatched; an answer after the bound is discarded.
func (p *edgePreviews) readOpen(ctx context.Context, shares bool,
) ([]workspace.Workspace, map[string][]workspace.Share, error) {
	select {
	case p.reading <- struct{}{}:
	default:
		return nil, nil, errors.New("the last read of the open workspaces has not returned")
	}

	read, cancel := context.WithTimeout(ctx, previewBindRead)
	defer cancel()

	type answer struct {
		open   []workspace.Workspace
		shares map[string][]workspace.Share
		err    error
	}

	got := make(chan answer, 1)

	p.readers.Add(1)

	go func() {
		defer p.readers.Done()

		var a answer

		// THE SHARES FIRST, THEN THE WORKSPACES: a workspace that ended between the two reads
		// is read as ended, never as one still open whose shares were taken away, which
		// would tell a terminal its authorisation ended rather than its workspace.
		if shares {
			a.shares, a.err = p.a.OpenWorkspaceShares(read)
		}

		if a.err == nil {
			a.open, a.err = p.a.OpenWorkspaces(read)
		}

		// THE SLOT FIRST, so the next tick never finds it taken by a read that answered.
		<-p.reading

		got <- a
	}()

	select {
	case a := <-got:
		// AN ANSWER AT THE BOUND IS NOT ONE WITHIN IT: both may be ready at once, and the
		// deadline's timer may not have run yet, so the clock is asked too.
		deadline, _ := read.Deadline()
		if a.err == nil && (read.Err() != nil || !time.Now().Before(deadline)) {
			return nil, nil, fmt.Errorf("the open workspaces were read only at the bound of %s", previewBindRead)
		}

		return a.open, a.shares, a.err
	case <-read.Done():
		return nil, nil, fmt.Errorf("the open workspaces were not read in %s: %w", previewBindRead, read.Err())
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
