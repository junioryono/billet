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
)

// A relay channel is one connection a node dials after it registers, on which the plane
// opens streams to the node's guests without a command for each (#511, ADR-017 "Access"):
// a job's terminal, a workspace's terminal, a workspace's preview port. The node dials and
// the plane opens, so nothing on the node listens, and an open is the plane's asking, which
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

	// The node's refusals of a stream, by its code (nodeapi.Stream*).
	ErrStreamNotFound     = errors.New("nodeplane: the node holds no such instance")
	ErrStreamNotPermitted = errors.New("nodeplane: the workspace does not permit that port")
	ErrStreamNoListener   = errors.New("nodeplane: nothing in the guest is serving on that port")
	ErrStreamNotRunning   = errors.New("nodeplane: the workspace is not running yet")
	ErrStreamUnknownKind  = errors.New("nodeplane: the node does not know that kind of stream")
	ErrStreamBusy         = errors.New("nodeplane: the node holds as many relay streams as it may")
	// ErrStreamUnavailable is a node that could not reach the guest or could not tell,
	// and a refusal whose code this plane does not know.
	ErrStreamUnavailable = errors.New("nodeplane: the node could not reach the guest")
)

// refusalSentinels maps a node's code to what the plane answers.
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

// channel is a node process's relay channel.
type channel struct {
	incarnation string
	session     *mux.Session
}

// channelBook is each node's channels, on a lock of its own: dispatch holds the plane's
// mutex, and a channel arriving must not wait behind it.
type channelBook struct {
	mu       sync.Mutex
	channels map[channelKey]*channel
	// changed is closed, and replaced, whenever a channel arrives.
	changed chan struct{}
	// opts bounds every session; zero in production.
	opts mux.Options
}

// install takes a channel a node process dialled, in place of any it had. THE ONE IT
// REPLACES STOPS TAKING OPENS AT ONCE and closes when its last stream does, so a person's
// terminal on it is not cut because the node dialled again.
func (b *channelBook) install(key channelKey, incarnation string, session *mux.Session) {
	b.mu.Lock()
	if b.channels == nil {
		b.channels = map[channelKey]*channel{}
	}

	old := b.channels[key]
	b.channels[key] = &channel{incarnation: incarnation, session: session}

	if b.changed != nil {
		close(b.changed)
	}

	b.changed = make(chan struct{})
	b.mu.Unlock()

	go func() {
		<-session.Done()
		b.forget(key, session)
	}()

	if old != nil {
		go retire(old.session)
	}
}

// retire closes a replaced session once it carries nothing.
func retire(s *mux.Session) {
	s.GoAway()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for s.Streams() > 0 {
		select {
		case <-s.Done():
			return
		case <-tick.C:
		}
	}

	_ = s.Close()
}

// forget drops a channel that ended, unless another has replaced it.
func (b *channelBook) forget(key channelKey, session *mux.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if c := b.channels[key]; c != nil && c.session == session {
		delete(b.channels, key)
	}
}

// current is the channel the node process incarnation dialled, waiting up to channelWait
// for one. A channel another process of the node dialled is never answered: a superseded
// process reaches only what it held, and a stream is not one.
func (b *channelBook) current(ctx context.Context, key channelKey, incarnation string) (*mux.Session, error) {
	wait := time.NewTimer(channelWait)
	defer wait.Stop()

	for {
		b.mu.Lock()
		c := b.channels[key]

		if c != nil && c.incarnation != incarnation {
			// A SUPERSEDED PROCESS'S CHANNEL is closed when it is found, since nothing
			// will ever be opened on it again.
			delete(b.channels, key)
			go c.session.Close()
			c = nil
		}

		if c != nil && !c.session.Draining() {
			b.mu.Unlock()

			return c.session, nil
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

// closeAll ends every channel, for a plane that stops serving.
func (b *channelBook) closeAll() {
	b.mu.Lock()
	sessions := make([]*mux.Session, 0, len(b.channels))
	for _, c := range b.channels {
		sessions = append(sessions, c.session)
	}

	b.channels = nil
	b.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close()
	}
}

// CloseChannels ends every relay channel and every stream on them, for a control plane
// that is stopping: the nodes dial again wherever the controller is next.
func (p *Plane) CloseChannels() { p.channels.closeAll() }

// OpenNodeStream opens a relay stream to what open names on a node's guest, on the
// channel its current process dialled. ErrNoNode and ErrNoChannel say nothing about the
// guest; a refusal is the node's, by its sentinel. The caller closes the stream.
func (p *Plane) OpenNodeStream(ctx context.Context, nodeName string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	p.mu.Lock()
	n, known := p.nodes[nodeName]

	var incarnation string

	var version int
	if known {
		incarnation, version = n.incarnation, n.wireVersion
	}
	p.mu.Unlock()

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

	session, err := p.channels.current(ctx, channelKey{node: nodeName, class: nodeapi.ChannelInteractive}, incarnation)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", nodeName, err)
	}

	stream, err := session.Open(ctx, payload)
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

// refusedBy is a node's refusal as the plane answers it: by its code's sentinel, and a code
// this plane does not know as could-not-tell rather than any particular no.
func refusedBy(nodeName string, refused *mux.Refusal) error {
	sentinel, ok := refusalSentinels[refused.Code]
	if !ok {
		sentinel = ErrStreamUnavailable
	}

	if refused.Reason == "" {
		return fmt.Errorf("node %s: %w", nodeName, sentinel)
	}

	return fmt.Errorf("node %s: %w: %s", nodeName, sentinel, refused.Reason)
}

// channel takes a relay channel a node dialled. AUTHENTICATED BEFORE IT IS TAKEN: the
// wire's guard has named the node and fenced a superseded process, so the channel is the
// current process's. Nothing a stream on it carries is read here.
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
	// its connection, or when the plane closes it.
	node := r.PathValue("node")
	h.plane.channels.install(channelKey{node: node, class: class}, r.Header.Get(nodeapi.HeaderIncarnation),
		mux.Open(context.WithoutCancel(r.Context()), stream, opts))
}
