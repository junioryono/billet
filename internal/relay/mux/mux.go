// Package mux carries many streams over one connection: the relay channel a node
// dials to its control plane (#511, ADR-017 "Access"), on which the plane opens a
// stream to a guest's terminal or a workspace's preview port without asking the node
// over the long-poll for each one.
//
// ONE SIDE OPENS, THE OTHER ACCEPTS. The plane opens every stream and the node only
// accepts or refuses, because a registration proves who a node is and only what the
// plane asks proves what it may do: an open is that asking. A stream's bytes are the
// guest's and the person's, and NEITHER SIDE READS THEM: this package moves them and
// never decodes, logs or quotes one.
//
// A STREAM CANNOT STALL ITS NEIGHBOURS. Each direction of each stream has a credit
// window: a side sends no more than its peer granted, and grants more only as what it
// was sent is read. So the connection's reader never waits on a slow stream, and one
// person's stalled preview never holds up another's terminal.
//
// A LEAF: the standard library and internal/relay.
package mux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/relay"
)

// The frame types. A frame is a nine-byte header (its type, its stream's id and its
// payload's length, big-endian) and the payload.
const (
	typeOpen   byte = 1
	typeAccept byte = 2
	typeRefuse byte = 3
	typeData   byte = 4
	typeWindow byte = 5
	typeClose  byte = 6
	typeReset  byte = 7
	typePing   byte = 8
	typePong   byte = 9
	typeGoAway byte = 10
)

const headerSize = 9

// The bounds a frame is held to, each checked before anything is allocated for it.
const (
	// MaxPayload bounds a frame's payload, as a relay frame's is.
	MaxPayload = relay.MaxFrame
	// MaxOpen bounds what an open names.
	MaxOpen = 4 << 10
	// maxRefusal bounds a refusal's code and reason.
	maxRefusalCode   = 32
	maxRefusalReason = 512
	// chunk is the most a stream writes in one frame, so streams interleave.
	chunk = 16 << 10
)

// The defaults Options leaves to this package.
const (
	DefaultMaxStreams = 128
	DefaultMaxOpening = 16
	DefaultWindow     = 128 << 10
	DefaultPingEvery  = 15 * time.Second
	DefaultDeadAfter  = 45 * time.Second
)

// Why a stream was reset, as its RESET frame says.
const (
	// ResetNormal is a stream either end closed: its reader sees the end of the stream.
	ResetNormal byte = 0
	// ResetCancelled is an open its opener stopped waiting for.
	ResetCancelled byte = 1
	// ResetLost is a stream whose far end went: the guest, the node or the person.
	ResetLost byte = 2
	// ResetProtocol is a stream its peer broke the protocol on.
	ResetProtocol byte = 3
)

var (
	// ErrProtocol is a peer that broke the protocol: the session ends, and nothing it
	// sent is quoted.
	ErrProtocol = errors.New("mux: the peer broke the relay protocol")
	// ErrClosed is a session that has ended.
	ErrClosed = errors.New("mux: the relay channel has closed")
	// ErrDead is a session whose peer said nothing for longer than it may.
	ErrDead = errors.New("mux: the relay channel's peer stopped answering")
	// ErrGoingAway is a session its peer asked to open nothing more on.
	ErrGoingAway = errors.New("mux: the relay channel is going away")
	// ErrTooManyStreams is a session holding as many streams as it may.
	ErrTooManyStreams = errors.New("mux: the relay channel holds as many streams as it may")
	// ErrNotOpener is an open asked of the accepting side.
	ErrNotOpener = errors.New("mux: only the opening side opens a stream")
	// ErrStreamClosed is a read or a write on a stream this side closed.
	ErrStreamClosed = errors.New("mux: the stream is closed")
)

// ResetError is a stream its peer reset for a reason other than closing it.
type ResetError struct{ Code byte }

func (e *ResetError) Error() string {
	switch e.Code {
	case ResetCancelled:
		return "mux: the stream was cancelled"
	case ResetLost:
		return "mux: the stream's far end went"
	case ResetProtocol:
		return "mux: the stream broke the relay protocol"
	default:
		return fmt.Sprintf("mux: the stream was reset (%d)", e.Code)
	}
}

// Refusal is an open the accepting side refused, with a code from a closed vocabulary
// the caller defines and a reason the accepting side wrote. It never carries a guest's
// bytes.
type Refusal struct {
	Code   string
	Reason string
}

func (r *Refusal) Error() string {
	if r.Reason == "" {
		return "mux: the open was refused: " + r.Code
	}

	return "mux: the open was refused: " + r.Code + ": " + r.Reason
}

// RefuseBusy is the code this package refuses an open with when the accepting side
// holds as many streams, or is opening as many, as it may.
const RefuseBusy = "busy"

// refuseInternal is the code an accepting handler's error becomes when it is not a
// Refusal, so nothing an unclassified error says crosses the channel.
const refuseInternal = "internal"

// Handler answers an open on the accepting side: the far end the stream is joined
// to, or why not. A *Refusal is sent as it is, and any other error as an internal
// refusal that says nothing more. ctx ends when the stream does, or the session.
type Handler func(ctx context.Context, open []byte) (io.ReadWriteCloser, error)

// Options bounds a session. Zero fields take the defaults.
type Options struct {
	// MaxStreams bounds the streams open at once.
	MaxStreams int
	// MaxOpening bounds the opens an accepting side is answering at once.
	MaxOpening int
	// Window is each direction's credit per stream.
	Window uint32
	// PingEvery is how often a quiet session pings, and DeadAfter how long it waits
	// to hear anything before it ends.
	PingEvery time.Duration
	DeadAfter time.Duration
}

func (o Options) withDefaults() Options {
	if o.MaxStreams <= 0 {
		o.MaxStreams = DefaultMaxStreams
	}

	if o.MaxOpening <= 0 {
		o.MaxOpening = DefaultMaxOpening
	}

	if o.Window == 0 {
		o.Window = DefaultWindow
	}

	if o.PingEvery <= 0 {
		o.PingEvery = DefaultPingEvery
	}

	if o.DeadAfter <= 0 {
		o.DeadAfter = DefaultDeadAfter
	}

	return o
}

// Session is one connection carrying streams.
type Session struct {
	conn    io.ReadWriteCloser
	opts    Options
	opener  bool
	handler Handler

	// cancel ends the session's life, which every stream's derives from.
	cancel context.CancelFunc

	// openLock keeps opens' ids in the order they are written.
	openLock chan struct{}
	// wlock is one frame at a time on the connection: a channel rather than a mutex,
	// so a writer waiting behind a blocked write is one a synctest bubble can see.
	wlock chan struct{}

	mu       sync.Mutex
	streams  map[uint32]*Stream
	nextID   uint32 // the opener's next id
	lastID   uint32 // the highest id the acceptor has seen
	opening  int
	goingOut bool // this side said GOAWAY
	goingIn  bool // the peer said GOAWAY
	err      error
	heard    time.Time

	handlers sync.WaitGroup
	done     chan struct{}
}

// Open runs the opening side of a session over conn until it, or ctx, ends.
func Open(ctx context.Context, conn io.ReadWriteCloser, opts Options) *Session {
	return start(ctx, conn, opts, true, nil)
}

// Accept runs the accepting side of a session over conn until it, or ctx, ends: every
// open is answered by handler, whose far end is joined to the stream with relay.Bridge.
func Accept(ctx context.Context, conn io.ReadWriteCloser, opts Options, handler Handler) *Session {
	return start(ctx, conn, opts, false, handler)
}

func start(ctx context.Context, conn io.ReadWriteCloser, opts Options, opener bool, handler Handler) *Session {
	ctx, cancel := context.WithCancel(ctx)
	s := &Session{
		conn: conn, opts: opts.withDefaults(), opener: opener, handler: handler,
		cancel: cancel, streams: map[uint32]*Stream{}, nextID: 1, heard: time.Now(),
		wlock: make(chan struct{}, 1), openLock: make(chan struct{}, 1), done: make(chan struct{}),
	}

	go s.read(ctx)
	go s.keepAlive()

	// THE SESSION ENDS WITH ITS CONTEXT, and every stream on it.
	context.AfterFunc(ctx, func() { s.fail(ErrClosed) })

	return s
}

// Done is closed when the session has ended and every stream with it.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err is why the session ended: ErrClosed for a Close, nil while it runs.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

// Streams is how many streams are open.
func (s *Session) Streams() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.streams)
}

// Close ends the session and every stream on it.
func (s *Session) Close() error {
	s.fail(ErrClosed)
	<-s.done

	return nil
}

// Wait waits for the session to end and its handlers' joins to return.
func (s *Session) Wait() {
	<-s.done
	s.handlers.Wait()
}

// GoAway tells the peer to open nothing more, and refuses every open on this side;
// what is open goes on.
func (s *Session) GoAway() {
	s.mu.Lock()
	already := s.goingOut
	s.goingOut = true
	s.mu.Unlock()

	if !already {
		s.send(typeGoAway, 0, nil)
	}
}

// Draining says the peer, or this side, asked that nothing more be opened.
func (s *Session) Draining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.goingIn || s.goingOut
}

// fail ends the session for err, once: the connection closes, which ends the reader,
// and every stream is ended with it.
func (s *Session) fail(err error) {
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()

		return
	}

	s.err = err
	streams := make([]*Stream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.streams = map[uint32]*Stream{}
	s.mu.Unlock()

	s.cancel()
	_ = s.conn.Close()

	for _, st := range streams {
		st.end(err)
	}
}

// Open opens a stream naming open, and answers it once the accepting side accepted
// it. A *Refusal is the accepting side's answer; ctx ending first resets the stream.
func (s *Session) Open(ctx context.Context, open []byte) (*Stream, error) {
	if !s.opener {
		return nil, ErrNotOpener
	}

	if len(open) > MaxOpen {
		return nil, fmt.Errorf("mux: an open of %d bytes is past its bound of %d", len(open), MaxOpen)
	}

	s.mu.Lock()
	switch {
	case s.err != nil:
		err := s.err
		s.mu.Unlock()

		return nil, err
	case s.goingIn || s.goingOut:
		s.mu.Unlock()

		return nil, ErrGoingAway
	case len(s.streams) >= s.opts.MaxStreams:
		s.mu.Unlock()

		return nil, ErrTooManyStreams
	}

	s.mu.Unlock()

	// AN ID IS SENT IN THE ORDER IT WAS GIVEN, because the accepting side refuses one
	// below the last it saw: two opens racing between the id and the write would
	// otherwise end the session.
	select {
	case s.openLock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, s.Err()
	}

	s.mu.Lock()
	if len(s.streams) >= s.opts.MaxStreams {
		s.mu.Unlock()
		<-s.openLock

		return nil, ErrTooManyStreams
	}

	id := s.nextID
	s.nextID++
	st := s.newStream(id)
	s.streams[id] = st
	s.mu.Unlock()

	err := s.writeFrame(typeOpen, id, open)
	<-s.openLock

	if err != nil {
		s.forget(id)

		return nil, err
	}

	select {
	case answer := <-st.answer:
		if answer != nil {
			s.forget(id)

			return nil, answer
		}

		return st, nil
	case <-ctx.Done():
		// RESET, NOT FORGET ALONE: the accepting side may already have reached the far
		// end, and it closes it only when it hears the stream went.
		st.reset(ResetCancelled)

		return nil, ctx.Err()
	case <-s.done:
		return nil, s.Err()
	}
}

func (s *Session) newStream(id uint32) *Stream {
	st := &Stream{s: s, id: id, answer: make(chan error, 1), sendWindow: s.opts.Window, recvWindow: s.opts.Window}
	st.cond = sync.NewCond(&st.mu)

	return st
}

// madeOpen says this side, the opener, has sent an open of id.
func (s *Session) madeOpen(id uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.opener && id != 0 && id < s.nextID
}

// forget drops a stream from the session's table.
func (s *Session) forget(id uint32) {
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

func (s *Session) stream(id uint32) *Stream {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.streams[id]
}

// writeFrame writes one frame whole. A failure ends the session.
func (s *Session) writeFrame(kind byte, id uint32, payload []byte) error {
	if len(payload) > MaxPayload {
		return fmt.Errorf("mux: a payload of %d bytes is past its bound", len(payload))
	}

	buf := make([]byte, headerSize+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:], id)
	binary.BigEndian.PutUint32(buf[5:], uint32(len(payload)))
	copy(buf[headerSize:], payload)

	select {
	case s.wlock <- struct{}{}:
	case <-s.done:
		return s.Err()
	}
	defer func() { <-s.wlock }()

	if err := s.Err(); err != nil {
		return err
	}

	if _, err := s.conn.Write(buf); err != nil {
		s.fail(ErrClosed)

		return ErrClosed
	}

	return nil
}

// send writes a frame nothing waits on the answer to. A failure has ended the session
// already, which is the answer to it.
func (s *Session) send(kind byte, id uint32, payload []byte) {
	_ = s.writeFrame(kind, id, payload) //nolint:errcheck // a failed write has ended the session, which is the answer to it
}

// frame is one frame read.
type frame struct {
	kind    byte
	id      uint32
	payload []byte
}

// readFrame reads one frame, refusing a type nobody writes and a payload past its
// bound before it allocates for it.
func readFrame(r io.Reader) (frame, error) {
	var head [headerSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return frame{}, err
	}

	f := frame{kind: head[0], id: binary.BigEndian.Uint32(head[1:])}
	if f.kind < typeOpen || f.kind > typeGoAway {
		return frame{}, ErrProtocol
	}

	size := binary.BigEndian.Uint32(head[5:])
	bound := uint32(MaxPayload)
	if f.kind == typeOpen {
		bound = MaxOpen
	}

	if size > bound {
		return frame{}, ErrProtocol
	}

	f.payload = make([]byte, size)
	if _, err := io.ReadFull(r, f.payload); err != nil {
		return frame{}, err
	}

	return f, nil
}

// read is the session's one reader: it never waits on a stream, because no stream is
// sent more than it granted.
func (s *Session) read(ctx context.Context) {
	defer close(s.done)

	for {
		f, err := readFrame(s.conn)
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				s.fail(ErrProtocol)
			} else {
				s.fail(ErrClosed)
			}

			return
		}

		s.mu.Lock()
		s.heard = time.Now()
		s.mu.Unlock()

		if err := s.dispatch(ctx, f); err != nil {
			s.fail(err)

			return
		}
	}
}

func (s *Session) dispatch(ctx context.Context, f frame) error {
	switch f.kind {
	case typePing:
		if len(f.payload) != 8 {
			return ErrProtocol
		}

		go s.send(typePong, 0, f.payload)

		return nil
	case typePong:
		return nil
	case typeGoAway:
		s.mu.Lock()
		s.goingIn = true
		s.mu.Unlock()

		return nil
	case typeOpen:
		return s.opened(ctx, f)
	}

	st := s.stream(f.id)
	if st == nil {
		// A FRAME FOR A STREAM THIS SIDE HAS FORGOTTEN is the ordinary race of a close
		// crossing a frame in flight, and says nothing: an open cancelled while it was
		// being accepted is answered after it was forgotten, and the peer hears the reset
		// that cancelled it. Only an answer to an open this side never made is a broken
		// peer.
		if (f.kind == typeAccept || f.kind == typeRefuse) && !s.madeOpen(f.id) {
			return ErrProtocol
		}

		return nil
	}

	switch f.kind {
	case typeAccept:
		if !s.opener || len(f.payload) != 0 {
			return ErrProtocol
		}

		return st.accepted(nil)
	case typeRefuse:
		if !s.opener {
			return ErrProtocol
		}

		r, err := parseRefusal(f.payload)
		if err != nil {
			return err
		}

		return st.accepted(r)
	case typeData:
		return st.received(f.payload)
	case typeWindow:
		if len(f.payload) != 4 {
			return ErrProtocol
		}

		st.granted(binary.BigEndian.Uint32(f.payload))

		return nil
	case typeClose:
		st.remoteClosed()

		return nil
	case typeReset:
		if len(f.payload) != 1 {
			return ErrProtocol
		}

		s.forget(st.id)

		if f.payload[0] == ResetNormal {
			st.end(io.EOF)
		} else {
			st.end(&ResetError{Code: f.payload[0]})
		}

		return nil
	}

	return ErrProtocol
}

// opened answers an open on the accepting side.
func (s *Session) opened(ctx context.Context, f frame) error {
	if s.opener {
		return ErrProtocol
	}

	s.mu.Lock()
	// AN ID IS NEVER USED TWICE: a stream's frames are routed by it, and one the opener
	// reused would join a new open to an old stream's far end.
	if f.id == 0 || f.id <= s.lastID {
		s.mu.Unlock()

		return ErrProtocol
	}

	s.lastID = f.id

	if s.goingOut || len(s.streams) >= s.opts.MaxStreams || s.opening >= s.opts.MaxOpening {
		s.mu.Unlock()

		return s.writeFrame(typeRefuse, f.id, refusalPayload(&Refusal{Code: RefuseBusy,
			Reason: "the node holds as many relay streams as it may"}))
	}

	st := s.newStream(f.id)
	s.streams[f.id] = st
	s.opening++
	s.handlers.Add(1)
	s.mu.Unlock()

	go s.answer(ctx, st, f.payload)

	return nil
}

// answer runs the handler for one open and joins what it reached to the stream.
func (s *Session) answer(ctx context.Context, st *Stream, open []byte) {
	defer s.handlers.Done()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	st.mu.Lock()
	st.cancelHandler = cancel
	gone := st.err != nil
	st.mu.Unlock()

	var (
		far io.ReadWriteCloser
		err error
	)

	if !gone {
		far, err = s.handler(ctx, open)
	}

	s.mu.Lock()
	s.opening--
	s.mu.Unlock()

	if gone || ctx.Err() != nil {
		// THE OPENER WENT WHILE THIS WAS ANSWERED: whatever was reached is closed, or a
		// guest's terminal stays open with nobody at the other end.
		if far != nil {
			_ = far.Close()
		}

		s.forget(st.id)

		return
	}

	if err != nil {
		r := &Refusal{Code: refuseInternal}
		if refused, ok := errors.AsType[*Refusal](err); ok {
			r = refused
		}

		s.forget(st.id)
		s.send(typeRefuse, st.id, refusalPayload(r))

		return
	}

	if err := s.writeFrame(typeAccept, st.id, nil); err != nil {
		_ = far.Close()

		return
	}

	relay.Bridge(ctx, far, st)
}

// refusalPayload is a refusal on the wire: the code's length, the code and the
// reason, each cut to its bound.
func refusalPayload(r *Refusal) []byte {
	code, reason := r.Code, r.Reason
	if len(code) > maxRefusalCode {
		code = code[:maxRefusalCode]
	}

	if len(reason) > maxRefusalReason {
		reason = reason[:maxRefusalReason]
	}

	out := make([]byte, 0, 1+len(code)+len(reason))
	out = append(out, byte(len(code)))
	out = append(out, code...)

	return append(out, reason...)
}

func parseRefusal(p []byte) (*Refusal, error) {
	if len(p) < 1 {
		return nil, ErrProtocol
	}

	n := int(p[0])
	if n == 0 || n > maxRefusalCode || 1+n > len(p) || len(p)-1-n > maxRefusalReason {
		return nil, ErrProtocol
	}

	return &Refusal{Code: printable(p[1 : 1+n]), Reason: printable(p[1+n:])}, nil
}

// printable keeps what a refusal says to printable ASCII, so a peer cannot write
// control sequences into a log or a terminal through one.
func printable(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		} else {
			out = append(out, '?')
		}
	}

	return string(out)
}

// keepAlive pings a session and ends it once nothing has been heard for DeadAfter.
func (s *Session) keepAlive() {
	ticker := time.NewTicker(s.opts.PingEvery)
	defer ticker.Stop()

	var nonce uint64

	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}

		s.mu.Lock()
		quiet := time.Since(s.heard)
		s.mu.Unlock()

		if quiet > s.opts.DeadAfter {
			s.fail(ErrDead)

			return
		}

		nonce++

		var p [8]byte
		binary.BigEndian.PutUint64(p[:], nonce)

		// BESIDE THIS LOOP: a peer that stopped reading blocks the write, and this loop
		// must still see the silence and end the session, which unblocks it.
		go s.send(typePing, 0, p[:])
	}
}

// Stream is one stream: bytes both ways, held to its windows.
type Stream struct {
	s      *Session
	id     uint32
	answer chan error

	mu   sync.Mutex
	cond *sync.Cond
	// buf is what the peer sent and nothing has read yet.
	buf [][]byte
	// sendWindow is how much more this side may send, recvWindow how much more the
	// peer may, and consumed what was read since the last grant.
	sendWindow uint32
	recvWindow uint32
	consumed   uint32
	// remoteDone is the peer's half-close; localClosedWrite this side's.
	remoteDone       bool
	localClosedWrite bool
	// err ends both directions: io.EOF for a normal reset, else why.
	err           error
	answered      bool
	cancelHandler context.CancelFunc
}

// ID is the stream's id on its session.
func (st *Stream) ID() uint32 { return st.id }

// accepted delivers the accepting side's answer to the open waiting for it, once.
func (st *Stream) accepted(r *Refusal) error {
	st.mu.Lock()
	if st.answered {
		st.mu.Unlock()

		return ErrProtocol
	}

	st.answered = true
	st.mu.Unlock()

	// NEVER BLOCKING: the session's end may have answered the open first, and the
	// reader must not wait on a channel nobody drains.
	var answer error
	if r != nil {
		answer = r
	}

	select {
	case st.answer <- answer:
	default:
	}

	return nil
}

// received queues what the peer sent, refusing more than it was granted.
func (st *Stream) received(p []byte) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.err != nil || st.remoteDone {
		// A FRAME CROSSING A CLOSE is dropped: this side is not reading any more, and
		// the peer hears the reset.
		return nil
	}

	if uint32(len(p)) > st.recvWindow {
		return ErrProtocol
	}

	st.recvWindow -= uint32(len(p))
	if len(p) > 0 {
		st.buf = append(st.buf, p)
	}

	st.cond.Broadcast()

	return nil
}

// granted adds credit the peer gave.
func (st *Stream) granted(n uint32) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if uint64(st.sendWindow)+uint64(n) > uint64(^uint32(0)) {
		st.sendWindow = ^uint32(0)
	} else {
		st.sendWindow += n
	}

	st.cond.Broadcast()
}

// remoteClosed is the peer saying it will send nothing more.
func (st *Stream) remoteClosed() {
	st.mu.Lock()
	defer st.mu.Unlock()

	st.remoteDone = true
	st.cond.Broadcast()
}

// end ends the stream for err, once, waking everything waiting on it.
func (st *Stream) end(err error) {
	st.mu.Lock()
	if st.err == nil {
		st.err = err
	}

	// WHAT THIS SIDE CLOSED IT WILL NOT READ; what a peer sent before its reset is
	// still read, up to the end of the stream.
	if errors.Is(err, ErrStreamClosed) {
		st.buf = nil
	}

	cancel := st.cancelHandler
	st.cond.Broadcast()
	st.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	// AN OPEN STILL WAITING hears the session's end.
	select {
	case st.answer <- err:
	default:
	}
}

// Read reads what the peer sent: io.EOF once the peer closed and everything sent was
// read, or once a normal reset arrived.
func (st *Stream) Read(p []byte) (int, error) {
	st.mu.Lock()

	for len(st.buf) == 0 && st.err == nil && !st.remoteDone {
		st.cond.Wait()
	}

	if len(st.buf) == 0 {
		err := st.err
		st.mu.Unlock()

		if err == nil {
			return 0, io.EOF
		}

		return 0, err
	}

	n := copy(p, st.buf[0])
	if n == len(st.buf[0]) {
		st.buf[0] = nil
		st.buf = st.buf[1:]
	} else {
		st.buf[0] = st.buf[0][n:]
	}

	st.consumed += uint32(n)

	var grant uint32
	if st.consumed >= st.s.opts.Window/4 && st.err == nil {
		grant = st.consumed
		st.recvWindow += grant
		st.consumed = 0
	}
	st.mu.Unlock()

	if grant > 0 {
		var w [4]byte
		binary.BigEndian.PutUint32(w[:], grant)
		st.s.send(typeWindow, st.id, w[:])
	}

	return n, nil
}

// Write sends p, waiting for credit, a frame at a time so streams interleave.
func (st *Stream) Write(p []byte) (int, error) {
	written := 0

	for written < len(p) {
		st.mu.Lock()
		for st.sendWindow == 0 && st.err == nil && !st.localClosedWrite {
			st.cond.Wait()
		}

		if err := st.writeErr(); err != nil {
			st.mu.Unlock()

			return written, err
		}

		n := min(len(p)-written, chunk, int(st.sendWindow))
		st.sendWindow -= uint32(n)
		st.mu.Unlock()

		if err := st.s.writeFrame(typeData, st.id, p[written:written+n]); err != nil {
			return written, err
		}

		written += n
	}

	return written, nil
}

func (st *Stream) writeErr() error {
	switch {
	case st.localClosedWrite:
		return ErrStreamClosed
	case st.err == nil:
		return nil
	case errors.Is(st.err, io.EOF):
		return ErrStreamClosed
	default:
		return st.err
	}
}

// CloseWrite says this side will send nothing more; the peer reads the end of the
// stream once it has read everything before it.
func (st *Stream) CloseWrite() error {
	st.mu.Lock()
	over := st.localClosedWrite || st.err != nil

	if !over {
		st.localClosedWrite = true
		st.cond.Broadcast()
	}
	st.mu.Unlock()

	if over {
		return nil
	}

	return st.s.writeFrame(typeClose, st.id, nil)
}

// Close ends the stream both ways.
func (st *Stream) Close() error {
	st.reset(ResetNormal)

	return nil
}

// Reset ends the stream both ways, telling the peer why.
func (st *Stream) Reset(code byte) { st.reset(code) }

func (st *Stream) reset(code byte) {
	st.mu.Lock()
	already := st.err != nil
	st.mu.Unlock()

	st.s.forget(st.id)
	st.end(ErrStreamClosed)

	if !already {
		st.s.send(typeReset, st.id, []byte{code})
	}
}
