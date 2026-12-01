package mux

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A REFUSAL READ BEFORE THE CHANNEL CLOSED IS THE OPEN'S ANSWER: the accepting side refuses
// and closes at once, both are seen before the open waits for its answer, and the open
// still hears the refusal, not a closed channel. Several times, since which of two ready
// answers a wait takes is not ordered.
func TestARefusalReadBeforeTheChannelClosedIsTheAnswer(t *testing.T) {
	t.Parallel()

	for range 20 {
		a, b := net.Pipe()
		s := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: time.Hour})

		release := make(chan struct{})
		s.openWritten = func() { <-release }

		answered := make(chan error, 1)

		go func() {
			_, err := s.Open(t.Context(), nil)
			answered <- err
		}()

		f, err := readFrame(b)
		if err != nil || f.kind != typeOpen {
			t.Fatalf("the peer read %v, %v; want the open", f.kind, err)
		}

		writeRaw(b, typeRefuse, f.id, refusalPayload(&Refusal{Code: "not_permitted"}))
		_ = b.Close()

		// BOTH SEEN BEFORE THE OPEN WAITS: the refusal was read before the end of the
		// connection, and the session has ended.
		<-s.Done()
		close(release)

		err = <-answered

		r, ok := errors.AsType[*Refusal](err)
		if !ok || r.Code != "not_permitted" {
			t.Fatalf("an open refused just before its channel closed answered %v, want its refusal", err)
		}
	}
}

// A STREAM RESET BEFORE ITS ACCEPT IS WRITTEN IS NEVER ACCEPTED: whether it is established is
// decided as the accept holds the connection, so a normal close that came first is a close
// of a stream never established. No accept is sent for it, the far end is let go, and the
// session goes on. The reset is read at exactly that point, with the accept holding the
// connection and not yet decided.
func TestAStreamResetBeforeItsAcceptIsNeverAccepted(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()

	far := &closeRecorder{closed: make(chan struct{})}
	turn := make(chan struct{})
	decide := make(chan struct{})

	var once sync.Once

	release := func() { once.Do(func() { close(decide) }) }

	acceptor := Accept(t.Context(), b, Options{PingEvery: time.Hour, DeadAfter: time.Hour},
		func(context.Context, []byte) (io.ReadWriteCloser, error) {
			near, _ := net.Pipe()
			far.ReadWriteCloser = near

			return far, nil
		})
	acceptor.acceptTurn = func() {
		close(turn)
		<-decide
	}

	// RELEASED AND JOINED HOWEVER THE TEST ENDS, so a failure never leaves the handler
	// waiting on the gate.
	t.Cleanup(func() {
		release()
		_ = a.Close()
		_ = acceptor.Close()
		acceptor.Wait()
	})

	frames := make(chan frame, 16)

	go func() {
		defer close(frames)

		for {
			f, err := readFrame(a)
			if err != nil {
				return
			}

			frames <- f
		}
	}()

	writeRaw(a, typeOpen, 1, nil)

	// THE ACCEPT HOLDS THE CONNECTION, undecided, and the reset arrives now.
	select {
	case <-turn:
	case <-time.After(10 * time.Second):
		t.Fatal("the accept never took the connection")
	}

	writeRaw(a, typeReset, 1, []byte{ResetNormal})
	waitFor(t, func() bool {
		st := acceptor.stream(1)
		if st == nil {
			return true
		}

		st.mu.Lock()
		defer st.mu.Unlock()

		return st.err != nil
	})

	release()

	select {
	case <-far.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("a stream reset before its accept was written kept its far end")
	}

	waitFor(t, func() bool { return acceptor.Streams() == 0 })

	// A PING AFTER, whose pong comes behind anything written for the stream.
	writeRaw(a, typePing, 0, make([]byte, 8))

	for f := range frames {
		if f.kind == typeAccept {
			t.Fatalf("stream %d was accepted after it was reset", f.id)
		}

		if f.kind == typePong {
			break
		}
	}

	if err := acceptor.Err(); err != nil {
		t.Fatalf("a stream reset before its accept ended the session: %v", err)
	}
}

// gatedConn is a connection whose writes wait until open is closed: a write that blocks on
// the wire, not one waiting for its turn.
type gatedConn struct {
	net.Conn

	open chan struct{}
}

func (c gatedConn) Write(p []byte) (int, error) {
	<-c.open

	return c.Conn.Write(p)
}

// PINGS AND PONGS ON THEIR WAY ARE ONE EACH, a write that blocks on the wire included: a
// session whose writer is stuck mid-write has one ping on its way however often its ticker
// fires, and one pong however many pings it is sent. Whichever the writer is stuck on, and
// once both are written the next ping is answered again.
func TestPingsAndPongsOnTheirWayAreOneEach(t *testing.T) {
	t.Parallel()

	for name, tickFirst := range map[string]bool{"stuck on a pong": false, "stuck on a ping": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				open := make(chan struct{})
				s := Open(t.Context(), gatedConn{Conn: a, open: open}, Options{PingEvery: time.Second, DeadAfter: time.Hour})

				if tickFirst {
					time.Sleep(time.Second)
					synctest.Wait()
				}

				// THE FIRST FRAME IS TAKEN, and its write blocks, before the rest arrive.
				writeRaw(b, typePing, 0, make([]byte, 8))
				synctest.Wait()

				for range 4 {
					writeRaw(b, typePing, 0, make([]byte, 8))
				}

				time.Sleep(5 * time.Second)
				synctest.Wait()

				if n := len(s.control); n != 1 {
					t.Fatalf("with a write stuck, %d frames are queued behind it, want one", n)
				}

				frames := make(chan frame, 16)

				go func() {
					defer close(frames)

					for {
						f, err := readFrame(b)
						if err != nil {
							return
						}

						frames <- f
					}
				}()

				close(open)
				synctest.Wait()

				count := func() (pings, pongs int) {
					for len(frames) > 0 {
						switch (<-frames).kind {
						case typePing:
							pings++
						case typePong:
							pongs++
						}
					}

					return pings, pongs
				}

				if pings, pongs := count(); pings != 1 || pongs != 1 {
					t.Fatalf("the stuck writer wrote %d pings and %d pongs, want one of each", pings, pongs)
				}

				// ONCE WRITTEN, the next ping is answered.
				writeRaw(b, typePing, 0, make([]byte, 8))
				synctest.Wait()

				if _, pongs := count(); pongs != 1 {
					t.Errorf("a ping after the pong was written was answered %d times, want once", pongs)
				}

				_ = s.Close()
				_ = b.Close()
			})
		})
	}
}

// closeThenWait is a connection whose Close closes it and then waits for release: the
// teardown that closed it is held between the close, which wakes the reader, and ending
// the streams.
type closeThenWait struct {
	net.Conn

	release chan struct{}
}

func (c closeThenWait) Close() error {
	err := c.Conn.Close()
	<-c.release

	return err
}

// A CLOSED SESSION HAS ENDED EVERY STREAM: Close returns only once the teardown that won
// has ended each of them, so nothing reading a stream is left waiting after it. The
// teardown that wins is another's, the watchdog's here, held after it closed the
// connection and woke the reader, and before it ended the streams.
func TestACloseReturnsOnceEveryStreamHasEnded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		release := make(chan struct{})

		opener := Open(t.Context(), closeThenWait{Conn: a, release: release}, Options{})
		acceptor := Accept(t.Context(), b, Options{}, echoHandler)

		streams := make([]*Stream, 0, 8)

		for range 8 {
			st, err := opener.Open(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}

			streams = append(streams, st)
		}

		go opener.fail(ErrDead)
		synctest.Wait()

		closed := make(chan struct{})

		go func() {
			_ = opener.Close()
			close(closed)
		}()

		synctest.Wait()

		ended := func() bool {
			for _, st := range streams {
				st.mu.Lock()
				err := st.err
				st.mu.Unlock()

				if err == nil {
					return false
				}
			}

			return true
		}

		select {
		case <-closed:
			if !ended() {
				t.Fatal("Close returned while the teardown that won had not ended every stream")
			}
		default:
		}

		close(release)
		synctest.Wait()

		select {
		case <-closed:
		default:
			t.Fatal("Close never returned once the teardown finished")
		}

		if !ended() {
			t.Error("a stream had not ended once its session closed")
		}

		_ = acceptor.Close()
	})
}

// A SESSION BEING TORN DOWN STARTS NOTHING: an open read while the teardown is under way,
// its stream table already taken and its streams not yet ended, is not answered, its
// handler never runs, and it is not counted.
func TestAnOpenReadDuringTeardownStartsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		gate := make(chan struct{})

		var once sync.Once

		release := func() { once.Do(func() { close(gate) }) }

		// RELEASED HOWEVER THE TEST ENDS, so a failed assertion never strands the teardown.
		t.Cleanup(release)

		var called atomic.Bool

		acceptor := Accept(t.Context(), closeThenWait{Conn: b, release: gate}, Options{},
			func(context.Context, []byte) (io.ReadWriteCloser, error) {
				called.Store(true)

				return echo(), nil
			})

		// THE TEARDOWN IS HELD inside the connection's close: under way, not finished.
		go acceptor.fail(ErrClosed)
		synctest.Wait()

		select {
		case <-acceptor.ended:
			t.Fatal("the teardown finished before it was held")
		default:
		}

		if err := acceptor.opened(t.Context(), frame{kind: typeOpen, id: 1}); !errors.Is(err, ErrClosed) {
			t.Fatalf("an open read during teardown answered %v, want the teardown's ErrClosed", err)
		}

		release()
		acceptor.Wait()
		_ = a.Close()

		if called.Load() {
			t.Error("an open read during teardown reached its handler")
		}

		if n := acceptor.Streams(); n != 0 {
			t.Errorf("an open read during teardown left %d streams counted", n)
		}
	})
}

// AN OPEN GIVEN UP BEFORE ITS FIRST BYTE IS NEVER WRITTEN: cancelled while it waits for the
// connection, it is not sent when the connection comes free, whichever the wait chose.
// Several times, since which of two ready cases a wait takes is not ordered.
func TestAnOpenGivenUpBeforeItsFirstByteIsNeverWritten(t *testing.T) {
	t.Parallel()

	for range 20 {
		a, b := net.Pipe()
		s := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: time.Hour})

		frames := make(chan frame, 16)

		go func() {
			defer close(frames)

			for {
				f, err := readFrame(b)
				if err != nil {
					return
				}

				frames <- f
			}
		}()

		// THE CONNECTION IS HELD, and the open is stopped once it has its id, before it
		// waits for the connection: both the cancellation and the connection are ready
		// when it does.
		s.wlock <- struct{}{}

		ctx, cancel := context.WithCancel(t.Context())
		reserved := make(chan struct{})
		proceed := make(chan struct{})

		s.openReserved = func() {
			close(reserved)
			<-proceed
		}

		answered := make(chan error, 1)

		go func() {
			_, err := s.Open(ctx, nil)
			answered <- err
		}()

		<-reserved
		cancel()
		<-s.wlock
		close(proceed)

		if err := <-answered; !errors.Is(err, context.Canceled) {
			t.Fatalf("an open given up answered %v, want context.Canceled", err)
		}

		writeRaw(b, typePing, 0, make([]byte, 8))

		// THE SESSION GOES ON: its pong comes, behind anything written for the open.
		ponged := false

		for !ponged {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatal("giving up an open ended the session")
				}

				if f.kind == typeOpen {
					t.Fatal("an open given up before its first byte was written")
				}

				ponged = f.kind == typePong
			case <-time.After(10 * time.Second):
				t.Fatal("the session never answered a ping after an open was given up")
			}
		}

		_ = s.Close()
		_ = b.Close()
	}
}

// THE CONTROL QUEUE IS SIZED BY THE STREAMS A SESSION MAY HOLD: one allowed more than the
// default is not ended for being busy.
func TestTheControlQueueFollowsTheStreamLimit(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	defer b.Close()

	s := Open(t.Context(), a, Options{MaxStreams: 4 * DefaultMaxStreams})
	defer s.Close()

	// PINNED APART FROM THE MULTIPLIER IT TESTS: four frames a stream.
	if got, want := cap(s.control), 4*4*DefaultMaxStreams; got != want {
		t.Errorf("a session holding up to %d streams queues %d control frames, want %d", 4*DefaultMaxStreams, got, want)
	}
}

// A STREAM RESET AS LOST DELIVERS NOTHING IT HAD NOT DELIVERED: input queued for a guest
// whose terminal was aborted never reaches it, where a normal reset still delivers what
// came before it.
func TestAStreamResetAsLostDeliversNothingQueued(t *testing.T) {
	t.Parallel()

	opener, acceptor := pair(t, echoHandler)

	for _, tc := range []struct {
		side *Session
		end  error
		want string
	}{
		{acceptor, &ResetError{Code: ResetLost}, ""},
		{acceptor, &ResetError{Code: ResetCancelled}, ""},
		{acceptor, io.EOF, "queued keys"},
		// THE OPENER STILL READS WHAT THE FAR END SENT BEFORE ITS RESET: a guest's Exit.
		{opener, &ResetError{Code: ResetLost}, "queued keys"},
	} {
		st := newStream(tc.side, 1<<20)
		if err := st.received([]byte("queued keys")); err != nil {
			t.Fatal(err)
		}

		st.end(tc.end)

		got, err := io.ReadAll(st)
		if string(got) != tc.want {
			t.Errorf("a stream (opener %v) ended by %v read %q (%v), want %q", tc.side.opener, tc.end, got, err,
				tc.want)
		}
	}
}

// DATA WAITING FOR THE CONNECTION WHEN ITS STREAM IS RESET IS NEVER SENT, and waits no
// longer: the reset wakes it while the connection is still another's, so nothing typed
// reaches a guest after its terminal was aborted and nothing holds the terminal's place.
func TestDataWaitingAtAResetIsNeverSent(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, echoHandler)

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// THE CONNECTION IS ANOTHER'S while the data waits for it, until the test ends.
	opener.wlock <- struct{}{}
	t.Cleanup(func() { <-opener.wlock })

	wrote := make(chan error, 1)

	go func() {
		_, err := st.Write([]byte("late keys"))
		wrote <- err
	}()

	waitForTheConnection(t, "TestDataWaitingAtAResetIsNeverSent")

	st.Reset(ResetLost)

	select {
	case err := <-wrote:
		if !errors.Is(err, ErrStreamClosed) {
			t.Errorf("data waiting at its stream's reset was written: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write still waits for the connection after its stream's reset")
	}
}

// A HALF-CLOSE WAITS BEHIND DATA ALREADY ADMITTED: data a Write took credit for before the
// half-close reaches the far end, and then the end of what this side sends, never the end
// first (which the peer would answer by dropping the data while the Write said it was
// sent). The writer is held just after its admission, while the half-close either sends its
// end or waits behind it.
func TestAHalfCloseKeepsTheDataBeforeIt(t *testing.T) {
	t.Parallel()

	got := make(chan string, 1)

	opener, _ := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := halfClosingPipe()

		go func() {
			defer far.Close()

			all, _ := io.ReadAll(far) //nolint:errcheck // the end is what is read for; what came before it is checked
			got <- string(all)
		}()

		return near, nil
	})

	for range 3 {
		st, err := opener.Open(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}

		// THE WRITER HELD JUST AFTER ITS ADMISSION, before it asks for its turn, and let go
		// however the test ends.
		admitted, proceed := make(chan struct{}), make(chan struct{})

		var let sync.Once

		letGo := func() { let.Do(func() { close(proceed) }) }
		t.Cleanup(letGo)

		st.mu.Lock()
		st.afterAdmit = func() {
			close(admitted)
			<-proceed
		}
		st.mu.Unlock()

		wrote := make(chan error, 1)

		go func() {
			_, err := st.Write([]byte("admitted"))
			wrote <- err
		}()

		select {
		case <-admitted:
		case err := <-wrote:
			t.Fatalf("the write returned before its admission: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the write was never admitted")
		}

		// THE HALF-CLOSE, which either sends its end at once or waits for the admitted data.
		closed := make(chan error, 1)

		go func() { closed <- st.CloseWrite() }()

		waitFor(t, func() bool {
			return len(closed) == 1 || goroutineIn("TestAHalfCloseKeepsTheDataBeforeIt", "(*Stream).CloseWrite",
				"sync.(*Cond).Wait")
		})

		letGo()
		if err := <-wrote; err != nil {
			t.Fatalf("data admitted before a half-close was refused: %v", err)
		}

		if err := <-closed; err != nil {
			t.Fatalf("the half-close: %v", err)
		}

		// THE FAR END READS THE DATA AND THEN THE HALF-CLOSE'S END, with the stream still
		// open the other way.
		select {
		case s := <-got:
			if s != "admitted" {
				t.Fatalf("the far end read %q before the half-close's end, want the data written first", s)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the far end never read the half-close's end")
		}

		_ = st.Close()
	}
}

// waitForTheConnection waits until a goroutine the named test started waits for its turn on
// a session's connection.
func waitForTheConnection(t *testing.T, test string) {
	t.Helper()

	waitFor(t, func() bool { return goroutineIn(test, "(*Session).writeFrameThen") })
}

// goroutineIn says a goroutine the named test started is in every one of frames.
func goroutineIn(test string, frames ...string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]

	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if !strings.Contains(g, test) {
			continue
		}

		in := true

		for _, f := range frames {
			in = in && strings.Contains(g, f)
		}

		if in {
			return true
		}
	}

	return false
}

// A HALF-CLOSE WAITING FOR THE CONNECTION WHEN ITS STREAM IS RESET RETURNS, and sends no
// close for a stream that ended: the connection stays another's throughout.
func TestAHalfCloseWaitingAtAResetReturns(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, echoHandler)

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	opener.wlock <- struct{}{}
	t.Cleanup(func() { <-opener.wlock })

	closed := make(chan error, 1)

	go func() { closed <- st.CloseWrite() }()

	waitForTheConnection(t, "TestAHalfCloseWaitingAtAResetReturns")

	st.Reset(ResetLost)

	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("a half-close at its stream's reset answered %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a half-close still waits for the connection after its stream's reset")
	}
}
