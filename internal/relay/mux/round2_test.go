package mux

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// closeRecorder is a far end whose Close the test sees.
type closeRecorder struct {
	io.ReadWriteCloser

	once   sync.Once
	closed chan struct{}
}

func (c *closeRecorder) CloseWrite() error {
	if h, ok := c.ReadWriteCloser.(halfCloser); ok {
		return h.CloseWrite()
	}

	return nil
}

func (c *closeRecorder) Close() error {
	c.once.Do(func() { close(c.closed) })

	return c.ReadWriteCloser.Close()
}

// A HALF-CLOSE FOLLOWED BY A CLOSE LETS THE FAR END GO: the far end has been told it will
// be sent nothing more and says nothing itself, and the close that follows must still close
// it, or a silent guest holds its connection, and the goroutines reading it, for ever.
func TestAHalfCloseThenACloseLetsTheFarEndGo(t *testing.T) {
	t.Parallel()

	sawEnd := make(chan struct{})
	far := &closeRecorder{closed: make(chan struct{})}

	opener, acceptor := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, guest := halfClosingPipe()
		far.ReadWriteCloser = near

		go func() {
			// IT READS TO THE HALF-CLOSE, SAYS SO, AND THEN SAYS NOTHING: no write of its own
			// can end the stream for the close under test.
			ignore(io.Copy(io.Discard, guest))
			close(sawEnd)
		}()

		return far, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	select {
	case <-sawEnd:
	case <-time.After(10 * time.Second):
		t.Fatal("the far end never heard the half-close")
	}

	select {
	case <-far.closed:
		t.Fatal("a half-close alone closed the far end")
	default:
	}

	_ = st.Close()

	select {
	case <-far.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("after a half-close and a close the far end was never let go")
	}

	waitFor(t, func() bool { return acceptor.Streams() == 0 })
}

// A FAR END THAT NEVER READS THE LAST BYTES IS LET GO AFTER finalDrain: delivering them is
// owed for a while, not for ever.
func TestAFarEndThatNeverReadsIsLetGoAfterTheDrain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		far := &closeRecorder{closed: make(chan struct{})}

		a, b := net.Pipe()
		opener := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: 2 * time.Hour})
		acceptor := Accept(t.Context(), b, Options{PingEvery: time.Hour, DeadAfter: 2 * time.Hour},
			func(context.Context, []byte) (io.ReadWriteCloser, error) {
				near, _ := net.Pipe()
				far.ReadWriteCloser = near

				return far, nil
			})

		st, err := opener.Open(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := st.Write([]byte("never read")); err != nil {
			t.Fatal(err)
		}

		_ = st.Close()

		time.Sleep(finalDrain - time.Second)
		synctest.Wait()

		select {
		case <-far.closed:
			t.Fatal("the far end was let go before the drain's bound")
		default:
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()

		select {
		case <-far.closed:
		default:
			t.Fatal("a far end that never read was held past the drain's bound")
		}

		_ = opener.Close()
		_ = acceptor.Close()
	})
}

// A NORMAL CLOSE BEFORE THE STREAM IS ESTABLISHED STOPS THE HANDLER: the drain is for what
// an established stream was sent, never for a reach nobody waits for any longer.
func TestANormalCloseBeforeTheStreamIsEstablishedStopsTheHandler(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()

	stopped := make(chan struct{})
	reached := make(chan struct{})

	acceptor := Accept(t.Context(), b, Options{}, func(ctx context.Context, _ []byte) (io.ReadWriteCloser, error) {
		close(reached)
		<-ctx.Done()
		close(stopped)

		return nil, ctx.Err()
	})

	t.Cleanup(func() {
		_ = a.Close()
		_ = acceptor.Close()
	})

	go func() { ignore(io.Copy(io.Discard, a)) }()

	writeRaw(a, typeOpen, 1, nil)
	<-reached
	writeRaw(a, typeReset, 1, []byte{ResetNormal})

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("a normal close before the stream was established left its handler reaching")
	}

	waitFor(t, func() bool { return acceptor.Streams() == 0 })

	// THE STREAM ENDED, NOT THE SESSION, which would stop the handler too.
	if err := acceptor.Err(); err != nil {
		t.Fatalf("a normal close of one stream ended the session: %v", err)
	}
}

// slowConn moves 4 KiB a second, as a slow link would: a write takes as long as what it
// carries, and moves.
type slowConn struct{ net.Conn }

func (c slowConn) Write(p []byte) (int, error) {
	time.Sleep(time.Duration((len(p)+4<<10-1)/(4<<10)) * time.Second)

	return c.Conn.Write(p)
}

// A SLOW WRITE THAT MOVES KEEPS THE SESSION: a frame that takes longer than the bound to
// write, piece by piece, is not a write that made no progress.
func TestASlowWriteThatMovesKeepsTheSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		s := Open(t.Context(), slowConn{a}, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second})

		stop := make(chan struct{})
		defer close(stop)

		// THE PEER READS EVERYTHING AND PINGS, so it is heard and its reads move.
		go func() { ignore(io.Copy(io.Discard, b)) }()
		go func() {
			tick := time.NewTicker(500 * time.Millisecond)
			defer tick.Stop()

			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					writeRaw(b, typePing, 0, make([]byte, 8))
				}
			}
		}()

		// SIXTEEN PIECES A SECOND EACH: sixteen seconds against a three-second bound.
		if err := s.writeFrame(nil, typeData, 1, make([]byte, MaxPayload)); err != nil {
			t.Fatalf("a slow write that moved failed: %v", err)
		}

		if err := s.Err(); err != nil {
			t.Fatalf("a slow write that moved ended the session: %v", err)
		}

		_ = s.Close()
		_ = b.Close()
	})
}

// A GRANT NOT YET WRITTEN ALLOWS THE PEER NOTHING: a peer that sends against credit it has
// not been sent is refused, however much this side has read.
func TestAGrantNotYetWrittenAllowsNothing(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	defer b.Close()

	s := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: time.Hour})
	defer s.Close()

	// THE CONNECTION IS HELD, so the grant read below is taken by the writer and not
	// written.
	s.wlock <- struct{}{}
	defer func() { <-s.wlock }()

	st := newStream(s, 1)

	s.mu.Lock()
	s.streams[1] = st
	s.mu.Unlock()

	if err := st.received(make([]byte, Window)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.ReadFull(st, make([]byte, grantAt)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()

		return !st.grantQueued
	})

	if err := st.received([]byte{1}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("a byte sent against a grant not yet written answered %v, want ErrProtocol", err)
	}
}

// A STREAM'S GRANTS JOIN ONE ANOTHER: while one grant is on its way to the peer, everything
// read after it is granted as one more, so a stream queues at most one grant however often
// it is read, and the grants written carry everything read.
func TestAStreamsGrantsJoinOneAnother(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	defer b.Close()

	s := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: time.Hour})
	defer s.Close()

	st := newStream(s, 1)

	s.mu.Lock()
	s.streams[1] = st
	s.mu.Unlock()

	if err := st.received(make([]byte, Window)); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, grantAt)

	// THE FIRST GRANT IS IN FLIGHT: taken by the writer, which waits for a peer not yet
	// reading.
	if _, err := io.ReadFull(st, buf); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()

		return !st.grantQueued && st.pendingGrant == 0
	})

	for range 3 {
		if _, err := io.ReadFull(st, buf); err != nil {
			t.Fatal(err)
		}
	}

	// THE PEER READS NOW, and sees what was written.
	var (
		frames int
		credit uint32
	)

	for credit < Window {
		f, err := readFrame(b)
		if err != nil {
			t.Fatal(err)
		}

		if f.kind == typeWindow {
			frames++
			credit += binary.BigEndian.Uint32(f.payload)
		}
	}

	if frames != 2 || credit != Window {
		t.Fatalf("four reads of a grant each were granted in %d frames for %d bytes, want 2 frames for %d",
			frames, credit, Window)
	}
}
