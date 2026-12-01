// Package mux carries many streams over one connection: the relay channel a node
// dials to its control plane (#511, ADR-040), on which the plane opens a stream to a
// guest's terminal or a workspace's preview port without asking the node over the
// long-poll for each one.
//
// ONE SIDE OPENS, THE OTHER ACCEPTS. The plane opens every stream and the node only
// accepts or refuses, because a registration proves who a node is and only what the
// plane asks proves what it may do: an open is that asking. A stream's bytes are the
// guest's and the person's, and NEITHER SIDE READS THEM: this package moves them and
// never decodes, logs or quotes one.
//
// A STREAM CANNOT STALL ITS NEIGHBOURS. Each direction of each stream has a credit
// window: a side sends no more than its peer granted, and grants more only as what it
// was sent is read. The session's one reader never writes: what it answers (a pong, a
// refusal, a grant, a reset) goes through a bounded queue a writer of its own drains.
// So one person's stalled preview never holds up another's terminal.
//
// A PEER THAT STOPS IS FOUND EITHER WAY: a session ends when nothing has been heard for
// its bound, and when a write has made no progress for it, since a peer can go on
// talking while it reads nothing.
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
	// 10 is reserved: a GOAWAY, which nothing sends, since a node never holds two
	// channels and the plane closes the one a node replaced.
)

const headerSize = 9

// The bounds a frame is held to, each checked from its header before anything is
// allocated for it.
const (
	// MaxPayload bounds a data frame's payload, as a relay frame's is.
	MaxPayload = relay.MaxFrame
	// MaxOpen bounds what an open names.
	MaxOpen = 4 << 10
	// maxRefusalCode and maxRefusalReason bound a refusal's code and reason.
	maxRefusalCode   = 32
	maxRefusalReason = 512
	// chunk is the most a stream writes in one frame, so streams interleave.
	chunk = 16 << 10
)

// Window is each direction's credit per stream: what a side may send before its peer
// grants more. A WIRE CONSTANT, never a setting: each side starts its peer's credit from
// it, and two that disagreed would starve a writer or end the session.
const Window = 128 << 10

// grantAt is how much a reader consumes before it grants it back.
const grantAt = Window / 4

// controlQueuePerStream bounds the frames waiting for the session's own writer, per
// stream the session may hold. A stream has at most one refusal, one grant waiting (they
// coalesce) and one reset, and the session one ping and one pong, so a healthy peer never
// fills it; one that lets it fill reads nothing, and the session ends.
const controlQueuePerStream = 4

// writePiece is the most one write to the connection carries, so a frame's progress is
// seen piece by piece and a slow link that moves is never taken for one that stopped.
const writePiece = 4 << 10

// finalDrain bounds how long what a peer sent before it closed has to reach the far end
// once the peer has gone: a far end that reads nothing would otherwise hold its stream.
const finalDrain = 30 * time.Second

// The defaults Options leaves to this package.
const (
	DefaultMaxStreams = 128
	DefaultMaxOpening = 16
	DefaultPingEvery  = 15 * time.Second
	DefaultDeadAfter  = 45 * time.Second
)

// Why a stream was reset, as its RESET frame says.
const (
	// ResetNormal is a stream either end closed: its reader sees the end of the stream.
	ResetNormal byte = 0
	// ResetCancelled is an open its opener stopped waiting for.
	ResetCancelled byte = 1
	// ResetLost is a stream whose far end failed: the guest, the node or the person.
	ResetLost byte = 2
)

var (
	// ErrProtocol is a peer that broke the protocol: the session ends, and nothing it
	// sent is quoted.
	ErrProtocol = errors.New("mux: the peer broke the relay protocol")
	// ErrClosed is a session that has ended.
	ErrClosed = errors.New("mux: the relay channel has closed")
	// ErrDead is a session whose peer stopped answering, or stopped reading.
	ErrDead = errors.New("mux: the relay channel's peer stopped answering")
	// ErrTooManyStreams is a session holding as many streams as it may.
	ErrTooManyStreams = errors.New("mux: the relay channel holds as many streams as it may")
	// ErrNotOpener is an open asked of the accepting side.
	ErrNotOpener = errors.New("mux: only the opening side opens a stream")
	// ErrStreamClosed is a read or a write on a stream this side closed, or a write after
	// this side said it would send nothing more.
	ErrStreamClosed = errors.New("mux: the stream is closed")
)

// ResetError is a stream its peer reset for a reason other than closing it.
type ResetError struct{ Code byte }

func (e *ResetError) Error() string {
	switch e.Code {
	case ResetCancelled:
		return "mux: the stream was cancelled"
	case ResetLost:
		return "mux: the stream's far end failed"
	default:
		return fmt.Sprintf("mux: the stream was reset (%d)", e.Code)
	}
}

// Refusal is an open the accepting side refused, with a code from a closed vocabulary
// the caller defines and a reason the accepting side wrote. It never carries a guest's
// bytes, and the opening side decides what to show of the reason.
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

// The codes this package refuses an open with itself. A caller's vocabulary uses the
// same words for the same answers.
const (
	// RefuseBusy is an accepting side holding as many streams, or answering as many
	// opens, as it may.
	RefuseBusy = "busy"
	// RefuseUnavailable is a handler that failed without saying why in a Refusal, or
	// panicked: nothing an unclassified error says crosses the channel.
	RefuseUnavailable = "unavailable"
)

// Handler answers an open on the accepting side: the far end the stream is joined to,
// or why not. A *Refusal is sent as it is, and any other error as RefuseUnavailable.
// ctx ends when the stream does, or the session.
type Handler func(ctx context.Context, open []byte) (io.ReadWriteCloser, error)

// Options bounds a session. Zero fields take the defaults.
type Options struct {
	// MaxStreams bounds the streams open at once.
	MaxStreams int
	// MaxOpening bounds the opens an accepting side is answering at once.
	MaxOpening int
	// PingEvery is how often a session pings, and DeadAfter how long it waits to hear
	// anything, or for a write to make progress, before it ends.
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

	if o.PingEvery <= 0 {
		o.PingEvery = DefaultPingEvery
	}

	if o.DeadAfter <= 0 {
		o.DeadAfter = DefaultDeadAfter
	}

	return o
}

// outFrame is a frame waiting for the session's writer. A grant names its stream, whose
// grants waiting are written as one when its turn comes.
type outFrame struct {
	kind    byte
	id      uint32
	payload []byte
	grant   *Stream
}

// Session is one connection carrying streams.
type Session struct {
	conn    io.ReadWriteCloser
	opts    Options
	opener  bool
	handler Handler

	// cancel ends the session's life, which every stream's derives from.
	cancel context.CancelFunc

	// openLock keeps opens' ids in the order they are written. wlock is one frame at a
	// time on the connection. Both are channels rather than mutexes, so a waiter is one a
	// caller can stop waiting as and a synctest bubble can see.
	openLock chan struct{}
	wlock    chan struct{}
	// control is what the reader, a reader's grant and a reset leave for the writer of
	// the session's own frames.
	control chan outFrame

	mu      sync.Mutex
	streams map[uint32]*Stream
	nextID  uint32 // the opener's next id
	lastID  uint32 // the highest id the acceptor has seen
	opening int
	// pingQueued and pongQueued are a ping and a pong not yet written, the pong carrying
	// pongPayload, the latest ping's: a session holds at most one of each.
	pingQueued  bool
	pongQueued  bool
	pongPayload []byte
	err         error
	heard       time.Time
	// writing is when the write in progress began, zero for none.
	writing time.Time

	handlers sync.WaitGroup
	// ended is closed once the teardown that won has ended every stream: done waits for
	// it, so a session seen done has no stream a reader is still blocked on.
	ended chan struct{}
	// openWritten is told each open that was written, before its answer is waited for,
	// acceptTurn each accept as it holds the connection, before it decides, and openReserved
	// each open given its id, before it waits for the connection. Set only by
	// this package's tests, to put an event at exactly that point.
	openWritten  func()
	acceptTurn   func()
	openReserved func()
	done         chan struct{}
}

// Open runs the opening side of a session over conn until it, or ctx, ends.
func Open(ctx context.Context, conn io.ReadWriteCloser, opts Options) *Session {
	return start(ctx, conn, opts, true, nil)
}

// Accept runs the accepting side of a session over conn until it, or ctx, ends: every
// open is answered by handler, whose far end is joined to the stream.
func Accept(ctx context.Context, conn io.ReadWriteCloser, opts Options, handler Handler) *Session {
	return start(ctx, conn, opts, false, handler)
}

func start(ctx context.Context, conn io.ReadWriteCloser, opts Options, opener bool, handler Handler) *Session {
	ctx, cancel := context.WithCancel(ctx)
	opts = opts.withDefaults()
	s := &Session{
		conn: conn, opts: opts, opener: opener, handler: handler,
		cancel: cancel, streams: map[uint32]*Stream{}, nextID: 1, heard: time.Now(),
		openLock: make(chan struct{}, 1), wlock: make(chan struct{}, 1),
		// SIZED BY THE STREAMS THIS SESSION MAY HOLD, not the default's: a session allowed
		// more is not ended for being busy.
		control: make(chan outFrame, controlQueuePerStream*opts.MaxStreams),
		done:    make(chan struct{}), ended: make(chan struct{}),
	}

	go s.read(ctx)
	go s.writeControl()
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

	close(s.ended)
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

	st, err := s.reserve()
	if err != nil {
		<-s.openLock

		return nil, err
	}

	if s.openReserved != nil {
		s.openReserved()
	}

	// AN OPEN GIVEN UP BEFORE ITS FIRST BYTE IS NOT WRITTEN, whichever the wait for the
	// connection chose: one already cancelled never holds the connection, or the opens
	// behind it.
	err = s.writeFrameThen(ctx.Done(), typeOpen, st.id, open, ctx.Err)
	<-s.openLock

	if err != nil {
		s.forget(st.id)

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, err
	}

	if s.openWritten != nil {
		s.openWritten()
	}

	select {
	case answer := <-st.answer:
		return s.answered(st, answer)
	case <-ctx.Done():
		// RESET, NOT FORGET ALONE: the accepting side may already have reached the far
		// end, and it closes it only when it hears the stream went.
		st.reset(ResetCancelled)

		return nil, ctx.Err()
	case <-s.done:
		// AN ANSWER ALREADY READ IS THE ANSWER, whichever the select chose: a refusal the
		// accepting side sent just before it closed is a refusal, not a closed channel.
		select {
		case answer := <-st.answer:
			return s.answered(st, answer)
		default:
			return nil, s.Err()
		}
	}
}

// answered is an open's answer: the stream, or why not.
func (s *Session) answered(st *Stream, answer error) (*Stream, error) {
	if answer != nil {
		s.forget(st.id)

		return nil, answer
	}

	return st, nil
}

// reserve takes the next id for an open, judged again now the open's turn has come:
// what the session became while it waited decides.
func (s *Session) reserve() (*Stream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case s.err != nil:
		return nil, s.err
	case len(s.streams) >= s.opts.MaxStreams:
		return nil, ErrTooManyStreams
	case s.nextID == ^uint32(0):
		// THE IDS ARE SPENT: the session ends, and its peer dials another, rather than
		// reusing an id the accepting side would refuse.
		go s.Close()

		return nil, ErrClosed
	}

	id := s.nextID
	s.nextID++

	st := newStream(s, id)
	s.streams[id] = st

	return st, nil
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

// writeFrame writes one frame whole, waiting its turn on the connection for as long as the
// session lasts. A failed write ends the session.
func (s *Session) writeFrame(kind byte, id uint32, payload []byte) error {
	return s.writeFrameThen(nil, kind, id, payload, nil)
}

// writeFrameThen writes one frame whole, waiting its turn until stop is closed. It runs
// before, if any, once the connection is this frame's and before its first byte goes: the
// last moment nothing of it can have reached the peer. An error from before leaves the
// frame unsent and is answered.
func (s *Session) writeFrameThen(stop <-chan struct{}, kind byte, id uint32, payload []byte,
	before func() error,
) error {
	buf := make([]byte, headerSize+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:], id)
	binary.BigEndian.PutUint32(buf[5:], uint32(len(payload)))
	copy(buf[headerSize:], payload)

	select {
	case s.wlock <- struct{}{}:
	case <-s.done:
		return s.Err()
	case <-stop:
		return context.Canceled
	}
	defer func() { <-s.wlock }()

	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()

		return err
	}

	s.mu.Unlock()

	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}

	// PIECE BY PIECE, each marking progress: the watchdog asks whether writes move, not
	// whether a whole frame finished in time.
	for len(buf) > 0 {
		n := min(len(buf), writePiece)

		s.mu.Lock()
		s.writing = time.Now()
		s.mu.Unlock()

		_, err := s.conn.Write(buf[:n])

		s.mu.Lock()
		s.writing = time.Time{}
		s.mu.Unlock()

		if err != nil {
			s.fail(ErrClosed)

			return ErrClosed
		}

		buf = buf[n:]
	}

	return nil
}

// sendControl leaves a frame for the session's own writer, never waiting: a queue full
// is a peer reading nothing, and the session ends.
func (s *Session) sendControl(kind byte, id uint32, payload []byte) {
	s.queue(outFrame{kind: kind, id: id, payload: payload})
}

func (s *Session) queue(f outFrame) {
	select {
	case s.control <- f:
	case <-s.done:
	default:
		s.fail(ErrDead)
	}
}

// writeControl writes what sendControl left, in order, until the session ends. A grant
// is written as everything its stream has granted by the time its turn comes.
func (s *Session) writeControl() {
	for {
		select {
		case f := <-s.control:
			// A GRANT'S ALLOWANCE GROWS AS ITS FRAME GOES, never while it only waits: the
			// peer may send against it only once it has read it, and not a byte before.
			var before func() error

			if f.grant != nil {
				f.payload = f.grant.takeGrant()
				grant, n := f.grant, binary.BigEndian.Uint32(f.payload)
				before = func() error {
					grant.allow(n)

					return nil
				}
			}

			// A PING OR A PONG ON ITS WAY IS ONE until it is written: one held here for the
			// connection still counts, so a writer kept waiting gathers no more of either.
			// A pong answers the latest ping read by the time it is taken; which ping a pong
			// answers decides nothing, since any frame heard keeps a session alive.
			if f.kind == typePong {
				s.mu.Lock()
				f.payload = s.pongPayload
				s.mu.Unlock()
			}

			if err := s.writeFrameThen(nil, f.kind, f.id, f.payload, before); err != nil {
				return
			}

			// PENDING UNTIL WRITTEN, a write that blocks included.
			if f.kind == typePing || f.kind == typePong {
				s.mu.Lock()
				if f.kind == typePing {
					s.pingQueued = false
				} else {
					s.pongQueued = false
				}
				s.mu.Unlock()
			}
		case <-s.done:
			return
		}
	}
}

// heardReader marks the session heard at every read that brings bytes, so a large frame
// arriving slowly is never taken for silence.
type heardReader struct{ s *Session }

func (r heardReader) Read(p []byte) (int, error) {
	n, err := r.s.conn.Read(p)
	if n > 0 {
		r.s.mu.Lock()
		r.s.heard = time.Now()
		r.s.mu.Unlock()
	}

	return n, err
}

// frame is one frame read.
type frame struct {
	kind    byte
	id      uint32
	payload []byte
}

// bound is what a frame of one kind may be: the most its payload carries, exactly that
// for a fixed one, and whether it names a stream.
type bound struct {
	most     int
	exact    bool
	onStream bool
}

// frameBounds are every kind's bounds; a kind not here is one nobody writes.
var frameBounds = map[byte]bound{
	typeOpen:   {most: MaxOpen, onStream: true},
	typeData:   {most: MaxPayload, onStream: true},
	typeRefuse: {most: 1 + maxRefusalCode + maxRefusalReason, onStream: true},
	typeWindow: {most: 4, exact: true, onStream: true},
	typeReset:  {most: 1, exact: true, onStream: true},
	typeAccept: {exact: true, onStream: true},
	typeClose:  {exact: true, onStream: true},
	typePing:   {most: 8, exact: true},
	typePong:   {most: 8, exact: true},
}

// readFrame reads one frame, refusing from its header alone a type nobody writes, a
// length its type cannot have, and a stream its type cannot name, before anything is
// allocated for it.
func readFrame(r io.Reader) (frame, error) {
	var head [headerSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return frame{}, err
	}

	f := frame{kind: head[0], id: binary.BigEndian.Uint32(head[1:])}
	size := binary.BigEndian.Uint32(head[5:])

	b, ok := frameBounds[f.kind]

	switch {
	case !ok:
		return frame{}, ErrProtocol
	case b.exact && size != uint32(b.most), !b.exact && size > uint32(b.most):
		return frame{}, ErrProtocol
	case b.onStream != (f.id != 0):
		return frame{}, ErrProtocol
	}

	f.payload = make([]byte, size)
	if _, err := io.ReadFull(r, f.payload); err != nil {
		return frame{}, err
	}

	return f, nil
}

// read is the session's one reader. It never writes and never waits on a stream: no
// stream is sent more than it granted, and what it answers goes to the control queue.
func (s *Session) read(ctx context.Context) {
	// DONE ONLY ONCE EVERY STREAM HAS ENDED, whichever teardown ended them: one that lost
	// the race to fail must not let a Close return while a stream's reader still waits.
	defer func() {
		s.fail(ErrClosed)
		<-s.ended
		close(s.done)
	}()

	for {
		f, err := readFrame(heardReader{s})
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				s.fail(ErrProtocol)
			} else {
				s.fail(ErrClosed)
			}

			return
		}

		if err := s.dispatch(ctx, f); err != nil {
			s.fail(err)

			return
		}
	}
}

func (s *Session) dispatch(ctx context.Context, f frame) error {
	switch f.kind {
	case typePing:
		s.mu.Lock()
		s.pongPayload = f.payload
		queue := !s.pongQueued
		s.pongQueued = true
		s.mu.Unlock()

		if queue {
			s.sendControl(typePong, 0, nil)
		}

		return nil
	case typePong:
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
		if !s.opener {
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
		st.granted(binary.BigEndian.Uint32(f.payload))

		return nil
	case typeClose:
		st.remoteClosed()

		return nil
	case typeReset:
		// THE OPENER FORGETS A RESET STREAM AT ONCE; AN ACCEPTING SIDE KEEPS IT COUNTED
		// UNTIL ITS JOIN HAS LET THE FAR END GO, which every path to the end of a join does,
		// so a stream still delivering a peer's last bytes is never one the bound forgets.
		if s.opener {
			s.forget(st.id)
		}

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

	// A SESSION BEING TORN DOWN STARTS NOTHING: its streams were taken for ending, and a
	// stream made now would miss that and reach a guest for nobody.
	if s.err != nil {
		err := s.err
		s.mu.Unlock()

		return err
	}

	// AN ID IS NEVER USED TWICE: a stream's frames are routed by it, and one the opener
	// reused would join a new open to an old stream's far end.
	if f.id <= s.lastID {
		s.mu.Unlock()

		return ErrProtocol
	}

	s.lastID = f.id

	if len(s.streams) >= s.opts.MaxStreams || s.opening >= s.opts.MaxOpening {
		s.mu.Unlock()

		s.sendControl(typeRefuse, f.id, refusalPayload(&Refusal{Code: RefuseBusy,
			Reason: "the node holds as many relay streams as it may"}))

		return nil
	}

	st := newStream(s, f.id)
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

	// THE STREAM KEEPS ITS PLACE UNTIL ITS ANSWER IS DONE: a refusal queued, or the join
	// ended and the far end let go, so the session's count of streams includes every far
	// end it still holds.
	defer s.forget(st.id)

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
		far, err = s.call(ctx, open)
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

		return
	}

	if err != nil {
		r := &Refusal{Code: RefuseUnavailable}
		if refused, ok := errors.AsType[*Refusal](err); ok {
			r = refused
		}

		s.sendControl(typeRefuse, st.id, refusalPayload(r))

		return
	}

	// ESTABLISHED AS THE ACCEPT TAKES THE CONNECTION, and only if no reset came first: an
	// opener that writes and closes the moment it hears the accept finds a stream whose
	// last bytes are delivered, and one that reset it before then stops the reach.
	if err := s.writeFrameThen(ctx.Done(), typeAccept, st.id, nil, func() error {
		if s.acceptTurn != nil {
			s.acceptTurn()
		}

		st.mu.Lock()
		defer st.mu.Unlock()

		if st.err != nil {
			return st.err
		}

		st.established = true

		return nil
	}); err != nil {
		_ = far.Close()

		return
	}

	join(ctx, far, st)
}

// call runs the handler, CONTAINING A PANIC: a handler is a provider's code reaching a
// guest, and one that panics must cost its open, never the process and everything else
// it runs. What the panic held is not quoted.
func (s *Session) call(ctx context.Context, open []byte) (io.ReadWriteCloser, error) {
	var (
		far io.ReadWriteCloser
		err error
	)

	func() {
		defer func() {
			if recover() != nil {
				far, err = nil, &Refusal{Code: RefuseUnavailable}
			}
		}()

		far, err = s.handler(ctx, open)
	}()

	return far, err
}

// halfCloser is a far end that can say it will be sent nothing more.
type halfCloser interface{ CloseWrite() error }

// join copies a stream and what its open reached both ways until both directions have
// ended, or ctx has. A direction's end is passed on as a half-close, so a far end that
// answers only once it has read everything still answers. A failure in either direction
// resets the stream as lost, so a truncated answer never reads as a whole one. A peer that
// closes the whole stream normally has what it sent before the close delivered, within
// finalDrain, and then the far end is closed: it is never left open with nobody to end it.
func join(ctx context.Context, far io.ReadWriteCloser, st *Stream) {
	var once sync.Once

	abort := func() {
		once.Do(func() {
			st.reset(ResetLost)
			_ = far.Close()
		})
	}

	stop := context.AfterFunc(ctx, abort)
	defer stop()

	toFar := make(chan struct{})
	copied := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		defer close(toFar)

		if _, err := io.Copy(far, st); err != nil {
			abort()

			return
		}

		// A WHOLE CLOSE is the closer's below; a half-close is passed on, and a far end
		// that cannot be told keeps its write side until the stream ends.
		if st.closedByPeer() {
			return
		}

		if c, ok := far.(halfCloser); ok {
			if err := c.CloseWrite(); err != nil {
				abort()
			}
		}
	})
	wg.Go(func() {
		if _, err := io.Copy(st, far); err != nil {
			// A PEER THAT CLOSED NORMALLY reads nothing more, which is not a failure: the
			// closer delivers what it sent and closes the far end.
			if !st.closedByPeer() {
				abort()
			}

			return
		}

		// A HALF-CLOSE THAT CANNOT BE SENT is a session that failed, which has ended the
		// stream already; the far end goes with it.
		if err := st.CloseWrite(); err != nil {
			abort()
		}
	})

	// THE CLOSER: once the peer has closed the whole stream, what it sent is delivered, or
	// finalDrain passes, and the far end goes.
	var closer sync.WaitGroup

	closer.Go(func() {
		select {
		case <-st.peerGone:
		case <-copied:
			return
		}

		drain := time.NewTimer(finalDrain)
		defer drain.Stop()

		select {
		case <-toFar:
		case <-drain.C:
		case <-copied:
		}

		_ = far.Close()
	})

	wg.Wait()
	close(copied)
	closer.Wait()

	_ = st.Close()
	_ = far.Close()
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

// keepAlive pings a session, and ends it once nothing has been heard for DeadAfter or a
// write has made no progress for that long.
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
		stuck := !s.writing.IsZero() && time.Since(s.writing) > s.opts.DeadAfter
		s.mu.Unlock()

		if quiet > s.opts.DeadAfter || stuck {
			s.fail(ErrDead)

			return
		}

		nonce++

		p := make([]byte, 8)
		binary.BigEndian.PutUint64(p, nonce)
		s.mu.Lock()
		queue := !s.pingQueued
		s.pingQueued = true
		s.mu.Unlock()

		if queue {
			s.sendControl(typePing, 0, p)
		}
	}
}

// Stream is one stream: bytes both ways, held to its windows.
type Stream struct {
	s      *Session
	id     uint32
	answer chan error
	// sendLock orders this stream's data and its half-close on the connection, so a
	// CLOSE never overtakes data a Write has already been given credit for.
	sendLock chan struct{}

	mu   sync.Mutex
	cond *sync.Cond
	// buf[off:] is what the peer sent and nothing has read yet, held in one slice so a
	// peer's many small frames cost no more than their bytes.
	buf []byte
	off int
	// sendWindow is how much more this side may send, recvWindow how much more the
	// peer may, and consumed what was read since the last grant.
	sendWindow uint32
	recvWindow uint32
	consumed   uint32
	// remoteDone is the peer's half-close; localClosedWrite this side's. admitted is the
	// data a Write admitted and has not yet sent, which a half-close waits behind.
	remoteDone       bool
	localClosedWrite bool
	admitted         int
	// afterAdmit, a test's, runs as a Write's data is admitted and before it is sent.
	afterAdmit func()
	// err ends both directions: io.EOF for a normal reset, else why.
	err           error
	answered      bool
	cancelHandler context.CancelFunc
	// peerGone is closed when the peer closes the whole stream normally.
	peerGone chan struct{}
	// ended is closed when the stream ends, whatever ended it, waking a writer still
	// waiting for its turn on the connection.
	ended chan struct{}
	// established is an accepted stream whose join has begun.
	established bool
	// pendingGrant is credit read and not yet granted back, and grantQueued whether a
	// grant is already waiting for the writer, which carries all of it when its turn comes.
	pendingGrant uint32
	grantQueued  bool
}

func newStream(s *Session, id uint32) *Stream {
	st := &Stream{s: s, id: id, answer: make(chan error, 1), sendLock: make(chan struct{}, 1),
		sendWindow: Window, recvWindow: Window, peerGone: make(chan struct{}), ended: make(chan struct{})}
	st.cond = sync.NewCond(&st.mu)

	return st
}

// closedByPeer says the peer closed the whole stream normally.
func (st *Stream) closedByPeer() bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	return errors.Is(st.err, io.EOF)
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

	// DECIDED AND PUBLISHED UNDER THE STREAM'S LOCK, as a teardown's answer is: whichever
	// takes the lock first is the open's answer, and the other finds the slot taken. NEVER
	// BLOCKING, since the reader must not wait on a channel nobody drains.
	var answer error
	if r != nil {
		answer = r
	}

	select {
	case st.answer <- answer:
	default:
	}
	st.mu.Unlock()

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
		if st.off > 0 && st.off >= len(st.buf)/2 {
			st.buf = append(st.buf[:0], st.buf[st.off:]...)
			st.off = 0
		}

		st.buf = append(st.buf, p...)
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
		close(st.ended)

		if errors.Is(err, io.EOF) {
			close(st.peerGone)
		}
	}

	// WHAT THIS SIDE CLOSED IT WILL NOT READ, nor, on the accepting side, what the opener
	// sent before it reset the stream as lost or cancelled, which is an abort: input queued
	// for a guest whose terminal ended for its authority is never delivered. The opener
	// still reads what the far end sent before its reset (a guest's Exit), and what a peer
	// sent before a normal reset is read by either, up to the end of the stream.
	if reset, ok := errors.AsType[*ResetError](err); (ok && reset.Code != ResetNormal && !st.s.opener) ||
		errors.Is(err, ErrStreamClosed) {
		st.buf, st.off = nil, 0
	}

	cancel := st.cancelHandler
	established := st.established
	st.cond.Broadcast()

	// AN OPEN STILL WAITING hears the session's end, published under the lock an answer
	// the reader read is published under.
	select {
	case st.answer <- err:
	default:
	}
	st.mu.Unlock()

	// A PEER THAT CLOSED NORMALLY still has its last bytes delivered on an established
	// stream: the join drains what it sent and then closes the far end, so a person's last
	// keystrokes, or a request followed by a close, are not lost. Anything else, and a normal
	// close before the stream was established, stops the handler at once.
	if cancel != nil && (!errors.Is(err, io.EOF) || !established) {
		cancel()
	}
}

// Read reads what the peer sent: io.EOF once the peer closed and everything sent was
// read, or once a normal reset arrived.
func (st *Stream) Read(p []byte) (int, error) {
	st.mu.Lock()

	for len(st.buf) == st.off && st.err == nil && !st.remoteDone {
		st.cond.Wait()
	}

	if len(st.buf) == st.off {
		err := st.err
		st.mu.Unlock()

		if err == nil {
			return 0, io.EOF
		}

		return 0, err
	}

	n := copy(p, st.buf[st.off:])
	st.off += n

	if st.off == len(st.buf) {
		st.buf, st.off = st.buf[:0], 0
	}

	st.consumed += uint32(n)

	// A GRANT JOINS ANY STILL WAITING, so a stream never has more than one in the
	// writer's queue however fast it is read.
	queue := false
	if st.consumed >= grantAt && st.err == nil && !st.remoteDone {
		st.pendingGrant += st.consumed
		st.consumed = 0
		queue = !st.grantQueued
		st.grantQueued = true
	}
	st.mu.Unlock()

	if queue {
		st.s.queue(outFrame{kind: typeWindow, id: st.id, grant: st})
	}

	return n, nil
}

// takeGrant is everything this stream has granted and not yet sent, as a WINDOW
// payload, and leaves nothing waiting. The allowance it makes grows only once it is
// written (allow).
func (st *Stream) takeGrant() []byte {
	st.mu.Lock()
	n := st.pendingGrant
	st.pendingGrant, st.grantQueued = 0, false
	st.mu.Unlock()

	w := make([]byte, 4)
	binary.BigEndian.PutUint32(w, n)

	return w
}

// allow lets the peer send n more, once a grant of n has been written.
func (st *Stream) allow(n uint32) {
	st.mu.Lock()
	st.recvWindow += n
	st.mu.Unlock()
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
		st.admitted++
		afterAdmit := st.afterAdmit
		st.mu.Unlock()

		if afterAdmit != nil {
			afterAdmit()
		}

		err := st.send(typeData, p[written:written+n])

		st.mu.Lock()
		st.admitted--
		st.cond.Broadcast()
		st.mu.Unlock()

		if err != nil {
			return written, err
		}

		written += n
	}

	return written, nil
}

// send writes one of this stream's frames in its turn, refusing data once this side has
// said it sends nothing more.
func (st *Stream) send(kind byte, payload []byte) error {
	if kind != typeData {
		select {
		case st.sendLock <- struct{}{}:
		case <-st.s.done:
			return st.s.Err()
		}
		defer func() { <-st.sendLock }()

		return st.s.writeFrame(kind, st.id, payload)
	}

	// DATA WAITS FOR ITS TURN ONLY WHILE ITS STREAM STANDS: a stream that ends while its
	// data waits, for this stream's turn or the connection's, sends nothing after its end.
	select {
	case st.sendLock <- struct{}{}:
	case <-st.s.done:
		return st.s.Err()
	case <-st.ended:
		return st.endedErr()
	}
	defer func() { <-st.sendLock }()

	if err := st.endedErr(); err != nil {
		return err
	}

	// ASKED AGAIN ONCE THE CONNECTION IS THIS FRAME'S, before its first byte. Only the
	// stream's end refuses it here: a half-close this side began waits behind data it
	// had already admitted.
	err := st.s.writeFrameThen(st.ended, kind, st.id, payload, st.endedErr)
	if errors.Is(err, context.Canceled) {
		if ended := st.endedErr(); ended != nil {
			return ended
		}
	}

	return err
}

// errStreamEnded is a half-close's own frame left unsent for a stream that ended first.
var errStreamEnded = errors.New("mux: the stream ended before its half-close")

// endedErr is writeErr once the whole stream has ended, and nil before.
func (st *Stream) endedErr() error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.err == nil {
		return nil
	}

	return st.writeErr()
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

		// BEHIND WHAT WAS ALREADY ADMITTED: data a Write took credit for before the
		// half-close goes first, so the peer never drops it as sent after the end.
		for st.admitted > 0 && st.err == nil {
			st.cond.Wait()
		}

		// A STREAM THAT ENDED MEANWHILE has nothing to close.
		over = st.err != nil
	}
	st.mu.Unlock()

	if over {
		return nil
	}

	select {
	case st.sendLock <- struct{}{}:
	case <-st.s.done:
		return st.s.Err()
	case <-st.ended:
		return nil
	}
	defer func() { <-st.sendLock }()

	// NO CLOSE FOR A STREAM THAT ENDED while it waited for its turn on the connection.
	err := st.s.writeFrameThen(st.ended, typeClose, st.id, nil, func() error {
		if st.endedErr() != nil {
			return errStreamEnded
		}

		return nil
	})
	if errors.Is(err, errStreamEnded) || errors.Is(err, context.Canceled) {
		return nil
	}

	return err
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

	st.end(ErrStreamClosed)

	if !already {
		st.s.sendControl(typeReset, st.id, []byte{code})
	}

	// THE OPENER GIVES THE STREAM'S PLACE UP AT ONCE; an accepting side's answer gives it up
	// once its join has ended.
	if st.s.opener {
		st.s.forget(st.id)
	}
}
