package mux

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// A HALF-CLOSE FOLLOWED BY A CLOSE LETS THE FAR END GO: the far end has been told it will
// be sent nothing more and says nothing itself, and the close that follows must still close
// it, or a silent guest holds its connection, and the goroutines reading it, for ever.
func TestAHalfCloseThenACloseLetsTheFarEndGo(t *testing.T) {
	t.Parallel()

	gone := make(chan struct{})

	opener, acceptor := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := halfClosingPipe()

		go func() {
			defer close(gone)

			ignore(io.Copy(io.Discard, far))

			// SILENT AFTER THE HALF-CLOSE, until something closes its connection: each
			// write is accepted only while the node's end still reads.
			for {
				if _, err := far.Write([]byte{0}); err != nil {
					return
				}

				time.Sleep(5 * time.Millisecond)
			}
		}()

		return near, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	go func() { ignore(io.Copy(io.Discard, st)) }()

	_ = st.Close()

	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("after a half-close and a close the far end was never let go")
	}

	waitFor(t, func() bool { return acceptor.Streams() == 0 })
}

// A REPLACED CHANNEL DELIVERS ITS LAST BYTES BEFORE IT ENDS: the opener writes, closes the
// stream and tells the node to open nothing more, and the node ends the channel only once
// the far end has what was written before the close, however slowly it reads.
func TestAReplacedChannelDeliversItsLastBytesBeforeItEnds(t *testing.T) {
	t.Parallel()

	got := make(chan string, 1)

	opener, acceptor := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()

		go func() {
			defer far.Close()

			// A SLOW FAR END: it reads only after the opener has closed and gone away.
			time.Sleep(300 * time.Millisecond)

			all, _ := io.ReadAll(far) //nolint:errcheck // what came before the close is what is checked
			got <- string(all)
		}()

		return near, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.Write([]byte("last words")); err != nil {
		t.Fatal(err)
	}

	_ = st.Close()
	opener.GoAway()

	select {
	case <-acceptor.Done():
		t.Fatal("the node ended the channel before the far end had what was written")
	case s := <-got:
		if s != "last words" {
			t.Fatalf("the far end read %q, want the last bytes", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the far end never read the last bytes")
	}

	// AND THEN THE NODE ENDS IT, having nothing left to carry, so the opener's retirement
	// need not cut it.
	select {
	case <-acceptor.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a node told to open nothing more never ended a channel carrying nothing")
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

// A STREAM'S GRANTS JOIN ONE ANOTHER: however often it is read while its grant waits for the
// writer, one grant is queued, and it carries everything read.
func TestAStreamsGrantsJoinOneAnother(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	defer b.Close()

	s := Open(t.Context(), a, Options{PingEvery: time.Hour, DeadAfter: time.Hour})
	defer s.Close()

	// THE WRITER IS HELD on the connection, so grants wait in the queue.
	s.wlock <- struct{}{}
	defer func() { <-s.wlock }()

	st := newStream(s, 1)

	s.mu.Lock()
	s.streams[1] = st
	s.mu.Unlock()

	if err := st.received(make([]byte, Window)); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, grantAt)
	for range 4 {
		if _, err := io.ReadFull(st, buf); err != nil {
			t.Fatal(err)
		}
	}

	// THE WRITER TOOK THE FIRST GRANT and waits for the connection with it, so at most one
	// more is queued: grants joined, not four of them.
	waitFor(t, func() bool { return len(s.control) <= 1 })

	if n := len(s.control); n > 1 {
		t.Fatalf("%d frames wait in the control queue after four grants of one stream", n)
	}

	st.mu.Lock()
	pending, queued := st.pendingGrant, st.grantQueued
	st.mu.Unlock()

	if !queued || pending == 0 {
		t.Fatalf("after four reads the stream holds %d of grant, queued %t", pending, queued)
	}

	if total := binary.BigEndian.Uint32(st.takeGrant()); total != pending {
		t.Errorf("the grant written carries %d, want all %d read", total, pending)
	}

	if err := s.Err(); err != nil {
		t.Errorf("the session ended: %v", err)
	}
}
