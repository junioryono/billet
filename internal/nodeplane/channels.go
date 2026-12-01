package nodeplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/wirecert"
)

// A relay channel is one connection a node dials after it registers, on which the plane
// opens streams to the node's guests without a command for each (#511, ADR-039): a job's
// terminal, a workspace's terminal, a workspace's preview port. The node dials and the
// plane opens, so nothing on the node listens, and an open is the plane's asking, which
// the node answers only for an instance it holds. NEITHER END READS WHAT A STREAM CARRIES.

// channelWait bounds how long an open waits for a node that should have a channel and has
// not dialled it yet: one that registered a moment ago, or whose channel just dropped.
const channelWait = 5 * time.Second

// maxStreamsPerChannel bounds the streams one channel carries at once, which with the mux's
// window bounds what one node can make the plane hold.
const maxStreamsPerChannel = mux.DefaultMaxStreams

var (
	// ErrNoChannel says a node has no relay channel to open a stream on: one older than
	// VersionRelayChannel, which never dials one, or one that did not dial in time. It
	// says nothing about the guest.
	ErrNoChannel = errors.New("nodeplane: the node has no relay channel")
	// ErrChannelTooOld is ErrNoChannel for a node whose wire is older than the channel.
	ErrChannelTooOld = fmt.Errorf("%w: its wire is older than the relay channel", ErrNoChannel)
	// ErrChannelRevoked is ErrNoChannel for a channel whose certificate was revoked
	// after it was dialled: it is closed, and the node dials again with whatever it holds.
	ErrChannelRevoked = fmt.Errorf("%w: its certificate has been revoked", ErrNoChannel)

	// The node's refusals of a stream, by its code (nodeapi.Stream*).
	ErrStreamNotFound     = errors.New("nodeplane: the node holds no such instance")
	ErrStreamNotPermitted = errors.New("nodeplane: the workspace does not permit that port")
	ErrStreamNoListener   = errors.New("nodeplane: nothing in the guest is serving on that port")
	// ErrStreamNotRunning is a workspace the node could not prove running yet: not a no,
	// and asked again later.
	ErrStreamNotRunning  = errors.New("nodeplane: the workspace could not be proved running yet")
	ErrStreamUnknownKind = errors.New("nodeplane: the node does not know that kind of stream")
	ErrStreamBusy        = errors.New("nodeplane: the node holds as many relay streams as it may")
	// ErrStreamUnavailable is could-not-tell: a node that could not reach the guest or
	// could not tell, a refusal whose code this plane does not know, and a channel whose
	// certificate could not be checked.
	ErrStreamUnavailable = errors.New("nodeplane: the guest could not be reached")
)

// refusalSentinels maps a node's code to what the plane answers. THE NODE'S REASON IS NOT
// SHOWN: a faulty or compromised node could put anything in it, and the code is the answer.
var refusalSentinels = map[string]error{
	nodeapi.StreamNotFound:     ErrStreamNotFound,
	nodeapi.StreamNotPermitted: ErrStreamNotPermitted,
	nodeapi.StreamNoListener:   ErrStreamNoListener,
	nodeapi.StreamNotRunning:   ErrStreamNotRunning,
	nodeapi.StreamUnknownKind:  ErrStreamUnknownKind,
	nodeapi.StreamUnavailable:  ErrStreamUnavailable,
	mux.RefuseBusy:             ErrStreamBusy,
}

// channelKey is one node's channel of one class.
type channelKey struct {
	node  string
	class nodeapi.ChannelClass
}

// admission says whether a channel may still be opened on: nil, ErrChannelRevoked for a
// certificate revoked since it was dialled, or any other error for could-not-tell.
type admission func(ctx context.Context) error

// channel is a node process's relay channel.
type channel struct {
	incarnation string
	session     *mux.Session
	admit       admission
}

// channelBook is each node's channels, on a lock of its own: dispatch holds the plane's
// mutex, and a channel arriving must not wait behind it.
type channelBook struct {
	mu sync.Mutex
	// channels is the one each node's process opens on now, and draining the ones it
	// replaced, which take no open and close with their last stream.
	channels map[channelKey]*channel
	draining map[channelKey]*channel
	// changed is closed, and replaced, whenever a channel arrives.
	changed chan struct{}
	// closed refuses every channel after the plane stopped serving: a connection hijacked
	// while it stopped would otherwise outlive it.
	closed bool
	// opts bounds every session; zero in production.
	opts mux.Options
}

// registration is what the plane knows of a node's registered process now: its
// incarnation and negotiated wire, or false for a node not registered.
type registration func() (incarnation string, version int, ok bool)

// retireGrace bounds how long a replaced channel that carries no stream waits for the node
// to close it, which the node does once it has delivered what the streams on it sent.
const retireGrace = 30 * time.Second

// THE LOCK ORDER IS THE BOOK'S, THEN THE PLANE'S: a registration is read under the book's
// lock, so that whether a channel is the registered process's and what the book does about
// it are one decision. Nothing holding the plane's mutex takes the book's.

// install takes a channel a node process dialled, in place of any it had, and answers
// false when the plane has stopped serving or the process that dialled it is not the one
// registered now: a dial validated before a successor registered never displaces the
// successor's channel. THE ONE IT REPLACES STOPS TAKING OPENS AT ONCE and closes when the
// node has delivered its last stream, so a person's terminal on it is not cut because the
// node dialled again; ONE draining channel is kept per node and class, and an older one is
// closed, so a node dialling again and again holds no more than two connections.
func (b *channelBook) install(key channelKey, c *channel, registered registration) bool {
	displaced, ok := b.take(key, c, registered)

	// CLOSED WITH THE BOOK'S LOCK LET GO: a close waits for its session's reader, and one
	// node's must not hold up every other node's opens and dials.
	if displaced != nil {
		_ = displaced.session.Close()
	}

	return ok
}

// take is install's decision, under the book's lock: whether the channel is taken, and a
// draining channel it displaces, which the caller closes.
func (b *channelBook) take(key channelKey, c *channel, registered registration) (*channel, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	incarnation, version, ok := registered()
	if b.closed || !ok || incarnation == "" || incarnation != c.incarnation ||
		version < nodeapi.VersionRelayChannel {
		return nil, false
	}

	if b.channels == nil {
		b.channels, b.draining = map[channelKey]*channel{}, map[channelKey]*channel{}
	}

	old := b.channels[key]
	b.channels[key] = c

	// ONLY A CHANNEL MOVING INTO THE DRAINING PLACE DISPLACES THE ONE THERE: a node whose
	// current channel dropped, dialling again, keeps the terminal still draining on the one
	// before it.
	var displaced *channel

	if old != nil {
		displaced = b.draining[key]
		b.draining[key] = old

		// STOPS TAKING OPENS NOW, under the lock: the retirement that waits for its streams
		// runs after.
		old.session.GoAway()

		go b.retire(key, old)
	}

	if b.changed != nil {
		close(b.changed)
	}

	b.changed = make(chan struct{})

	go func() {
		<-c.session.Done()
		b.forget(key, c)
	}()

	return displaced, true
}

// retire closes a replaced channel once it carries nothing and the node, told to open
// nothing more on it, has let it go: the node ends it once every stream it carried has
// delivered its last bytes. A node that does not is cut after retireGrace.
func (b *channelBook) retire(key channelKey, c *channel) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for c.session.Streams() > 0 {
		select {
		case <-c.session.Done():
			b.forget(key, c)

			return
		case <-tick.C:
		}
	}

	grace := time.NewTimer(retireGrace)
	defer grace.Stop()

	select {
	case <-c.session.Done():
	case <-grace.C:
		_ = c.session.Close()
	}

	b.forget(key, c)
}

// forget drops a channel that ended, wherever it is held.
func (b *channelBook) forget(key channelKey, c *channel) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.channels[key] == c {
		delete(b.channels, key)
	}

	if b.draining[key] == c {
		delete(b.draining, key)
	}
}

// errStopping is the book's answer once the plane has stopped serving.
var errStopping = fmt.Errorf("%w: the control plane is stopping", ErrNoChannel)

// current is the channel the node's registered process dialled, waiting up to channelWait
// for one. The registration is read on every pass and under the book's lock, so an open
// that began before the node registered again finds the new process's channel and never
// takes it for a stale one. Only a channel whose process is not the registered one is
// closed when found.
func (b *channelBook) current(ctx context.Context, key channelKey, registered registration) (*channel, error) {
	wait := time.NewTimer(channelWait)
	defer wait.Stop()

	for {
		b.mu.Lock()

		if b.closed {
			b.mu.Unlock()

			return nil, errStopping
		}

		incarnation, version, ok := registered()

		switch {
		case !ok:
			b.mu.Unlock()

			return nil, fmt.Errorf("%w: node %s is not registered", ErrNoNode, key.node)
		case version < nodeapi.VersionRelayChannel:
			b.mu.Unlock()

			return nil, ErrChannelTooOld
		}

		c := b.channels[key]

		if c != nil && c.incarnation != incarnation {
			// A PROCESS THAT IS NOT THE REGISTERED ONE reaches only what it held, and a
			// stream is not one: its channel is closed, since nothing will be opened on it.
			delete(b.channels, key)
			go c.session.Close()
			c = nil
		}

		if c != nil && c.session.Err() == nil && !c.session.Draining() {
			b.mu.Unlock()

			return c, nil
		}

		if b.changed == nil {
			b.changed = make(chan struct{})
		}

		changed := b.changed
		b.mu.Unlock()

		select {
		case <-changed:
		case <-wait.C:
			return nil, fmt.Errorf("%w: none was dialled within %s", ErrNoChannel, channelWait)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// stillCurrent says c is still the channel of the node's registered process, read again
// after anything that let the book's lock go.
func (b *channelBook) stillCurrent(key channelKey, c *channel, registered registration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	incarnation, version, ok := registered()

	return !b.closed && ok && version >= nodeapi.VersionRelayChannel && incarnation == c.incarnation &&
		b.channels[key] == c && c.session.Err() == nil && !c.session.Draining()
}

// closeAll ends every channel, the draining ones included, and refuses any that arrives
// after, for a plane that stops serving.
func (b *channelBook) closeAll() { b.end(true) }

// end ends every channel, the draining ones included. With stopping it refuses any that
// arrives after, and wakes every open waiting for one, which then hears that the plane is
// stopping rather than waiting out its bound.
func (b *channelBook) end(stopping bool) {
	b.mu.Lock()
	b.closed = b.closed || stopping

	sessions := make([]*mux.Session, 0, len(b.channels)+len(b.draining))
	for _, c := range b.channels {
		sessions = append(sessions, c.session)
	}

	for _, c := range b.draining {
		sessions = append(sessions, c.session)
	}

	b.channels, b.draining = nil, nil

	if stopping && b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
	b.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close()
	}
}

// remove closes and drops a node's channel that may no longer be opened on.
func (b *channelBook) remove(key channelKey, c *channel) {
	b.forget(key, c)
	_ = c.session.Close()
}

// CloseChannels ends every relay channel and every stream on them, and refuses any dialled
// after, for a control plane that is stopping: the nodes dial again wherever the controller
// is next.
func (p *Plane) CloseChannels() { p.channels.closeAll() }

// DropChannelsForTest ends every relay channel as a dropped connection would, and goes on
// taking the ones the nodes dial again.
//
// Exported for tests only: a dropped connection is what a node's redial answers, and a
// test cannot cut one from outside.
func (p *Plane) DropChannelsForTest() { p.channels.end(false) }

// registeredFor is the node's registered process, read under the plane's mutex.
func (p *Plane) registeredFor(nodeName string) (string, int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[nodeName]
	if !ok {
		return "", 0, false
	}

	return n.incarnation, n.wireVersion, true
}

// registrationOf is a node's registration as the book reads it.
func (p *Plane) registrationOf(nodeName string) registration {
	return func() (string, int, bool) { return p.registeredFor(nodeName) }
}

// openAttempts bounds how often an open chooses its channel again because the node
// registered again while its certificate was asked about.
const openAttempts = 3

// OpenNodeStream opens a relay stream to what open names on a node's guest, on the
// channel its registered process dialled. ErrNoNode and ErrNoChannel say nothing about the
// guest; a refusal is the node's, by its sentinel, and could-not-tell is
// ErrStreamUnavailable. The caller closes the stream.
func (p *Plane) OpenNodeStream(ctx context.Context, nodeName string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	_, version, known := p.registeredFor(nodeName)

	switch {
	case !known:
		return nil, fmt.Errorf("%w: node %s is not registered", ErrNoNode, nodeName)
	case version < nodeapi.VersionRelayChannel:
		return nil, fmt.Errorf("node %s: %w", nodeName, ErrChannelTooOld)
	}

	payload, err := json.Marshal(open)
	if err != nil {
		return nil, fmt.Errorf("nodeplane: encode a stream's open: %w", err)
	}

	key := channelKey{node: nodeName, class: nodeapi.ChannelInteractive}
	registered := p.registrationOf(nodeName)

	c, err := p.admittedChannel(ctx, key, registered)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", nodeName, err)
	}

	stream, err := c.session.Open(ctx, payload)
	refused, isRefusal := errors.AsType[*mux.Refusal](err)

	switch {
	case isRefusal:
		return nil, refusedBy(nodeName, refused)
	case errors.Is(err, mux.ErrTooManyStreams):
		return nil, fmt.Errorf("node %s: %w", nodeName, ErrStreamBusy)
	case errors.Is(err, mux.ErrClosed), errors.Is(err, mux.ErrDead), errors.Is(err, mux.ErrGoingAway),
		errors.Is(err, mux.ErrProtocol):
		return nil, fmt.Errorf("node %s: %w: %w", nodeName, ErrNoChannel, err)
	case err != nil:
		return nil, fmt.Errorf("node %s: %w", nodeName, err)
	}

	return stream, nil
}

// admittedChannel is the registered process's channel, its certificate asked about. THE
// CERTIFICATE IS ASKED ABOUT AT EVERY OPEN, as every request on the wire is: a channel
// outlives the request that dialled it, and a revocation must reach it. The asking reads
// the ledger with no lock held, so the channel is checked again after it: a node that
// registered again meanwhile has its new process's channel chosen instead, and an open
// never reaches a superseded process because its certificate check was slow.
func (p *Plane) admittedChannel(ctx context.Context, key channelKey, registered registration) (*channel, error) {
	for range openAttempts {
		c, err := p.channels.current(ctx, key, registered)
		if err != nil {
			return nil, err
		}

		admitted := c.admit(ctx)
		current := p.channels.stillCurrent(key, c, registered)

		// A CHANNEL PROVED REVOKED IS CLOSED, whichever process it belonged to.
		if errors.Is(admitted, ErrChannelRevoked) {
			p.channels.remove(key, c)
		}

		// WHAT WAS ASKED ABOUT A CHANNEL DISPLACED MEANWHILE IS NOT THE ANSWER: the channel
		// of the process registered now is chosen and asked about instead.
		if !current {
			continue
		}

		switch {
		case errors.Is(admitted, ErrChannelRevoked):
			return nil, admitted
		case admitted != nil:
			return nil, fmt.Errorf("%w: %w", ErrStreamUnavailable, admitted)
		}

		return c, nil
	}

	return nil, fmt.Errorf("%w: the node registered again while its channel was being admitted", ErrNoChannel)
}

// refusedBy is a node's refusal as the plane answers it: by its code's sentinel, a code
// this plane does not know as could-not-tell rather than any particular no, and nothing of
// the reason the node wrote.
func refusedBy(nodeName string, refused *mux.Refusal) error {
	sentinel, ok := refusalSentinels[refused.Code]
	if !ok {
		sentinel = ErrStreamUnavailable
	}

	return fmt.Errorf("node %s: %w", nodeName, sentinel)
}

// channel takes a relay channel a node dialled. AUTHENTICATED BEFORE IT IS TAKEN: the
// wire's guard has named the node and fenced a superseded process, and the channel is
// taken only from the process registered now, at a wire that dials one. Nothing a stream
// on it carries is read here.
func (h *handler) channel(w http.ResponseWriter, r *http.Request) {
	class := nodeapi.ChannelClass(r.PathValue("class"))
	if !class.Valid() {
		writeErr(w, http.StatusNotFound, "", "no such channel class")

		return
	}

	if r.Header.Get("Upgrade") != nodeapi.ChannelProtocol {
		writeErr(w, http.StatusBadRequest, "", "a relay channel upgrades to "+nodeapi.ChannelProtocol)

		return
	}

	node := r.PathValue("node")
	claimed := r.Header.Get(nodeapi.HeaderIncarnation)

	// THE REGISTERED PROCESS ITSELF, not merely one the guard did not fence: the guard
	// admits a request from a node no process is registered for, and one that claims no
	// incarnation while none is recorded, and neither is a process a stream may reach.
	incarnation, version, known := h.plane.registeredFor(node)
	if !known || incarnation == "" || incarnation != claimed || version < nodeapi.VersionRelayChannel {
		writeErr(w, http.StatusConflict, nodeapi.CodeSuperseded,
			"only the node process registered now, at a wire with a relay channel, may dial one")

		return
	}

	admit := h.channelAdmission(r, node)

	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "", "this connection cannot carry a relay channel")

		return
	}

	stream, err := upgraded(conn, rw, nodeapi.ChannelProtocol)
	if err != nil {
		_ = conn.Close()

		return
	}

	opts := h.plane.channels.opts
	if opts.MaxStreams == 0 {
		opts.MaxStreams = maxStreamsPerChannel
	}

	// THE CHANNEL OUTLIVES ITS REQUEST, which ends when this handler returns: it ends with
	// its connection, when the plane closes it, or when the plane stops serving.
	//
	// INSTALLED ONLY IF THE PROCESS IS STILL THE REGISTERED ONE, judged again under the
	// book's lock: a successor that registered while this connection was upgraded keeps its
	// channel, and this one is closed.
	session := mux.Open(context.WithoutCancel(r.Context()), stream, opts)
	if !h.plane.channels.install(channelKey{node: node, class: class},
		&channel{incarnation: claimed, session: session, admit: admit}, h.plane.registrationOf(node)) {
		_ = session.Close()
	}
}

// channelAdmission is how a channel's certificate is asked about at each open, as the
// guard asks at each request. A wire without certificates admits; a revocation list that
// cannot be read is could-not-tell.
func (h *handler) channelAdmission(r *http.Request, node string) admission {
	if !h.requireCert || h.revocations == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return func(context.Context) error { return nil }
	}

	leaf := r.TLS.PeerCertificates[0]
	serial := wirecert.Serial(leaf)
	issued := leaf.NotBefore.Add(wirecert.ClockSkew)
	revocations := h.revocations

	return func(ctx context.Context) error {
		revoked, err := revocations.CertRevokedFor(ctx, node, serial, issued)
		switch {
		case err != nil:
			return fmt.Errorf("could not check whether the channel's certificate has been revoked: %w", err)
		case revoked:
			return ErrChannelRevoked
		default:
			return nil
		}
	}
}
