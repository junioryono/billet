package mux

import (
	"context"
	"errors"
	"io"
	"net"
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
// decided as the accept takes the connection, so a normal close that came first is a close
// of a stream never established. No accept is sent for it, the far end is let go, and the
// session goes on.
func TestAStreamResetBeforeItsAcceptIsNeverAccepted(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()

	reached := make(chan struct{})
	far := &closeRecorder{closed: make(chan struct{})}

	acceptor := Accept(t.Context(), b, Options{PingEvery: time.Hour, DeadAfter: time.Hour},
		func(context.Context, []byte) (io.ReadWriteCloser, error) {
			near, _ := net.Pipe()
			far.ReadWriteCloser = near

			close(reached)

			return far, nil
		})

	t.Cleanup(func() {
		_ = a.Close()
		_ = acceptor.Close()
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

	// THE CONNECTION IS HELD, so the accept waits for its turn whatever the handler does.
	acceptor.wlock <- struct{}{}

	writeRaw(a, typeOpen, 1, nil)
	<-reached
	writeRaw(a, typeReset, 1, []byte{ResetNormal})

	// THE RESET HAS BEEN READ before the accept may take the connection.
	waitFor(t, func() bool {
		st := acceptor.stream(1)
		if st == nil {
			return true
		}

		st.mu.Lock()
		defer st.mu.Unlock()

		return st.err != nil
	})

	<-acceptor.wlock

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

// PINGS AND PONGS ON THEIR WAY ARE ONE EACH: a session whose writer is held has one ping
// on its way however often its ticker fires, and one pong however many pings it is sent,
// counting the one the writer holds waiting for the connection.
func TestPingsAndPongsWaitingAreOneEach(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		s := Open(t.Context(), a, Options{PingEvery: time.Second, DeadAfter: time.Hour})

		// THE WRITER IS HELD, so everything it is given waits.
		s.wlock <- struct{}{}

		for i := range byte(5) {
			writeRaw(b, typePing, 0, []byte{0, 0, 0, 0, 0, 0, 0, i})
		}

		time.Sleep(5 * time.Second)
		synctest.Wait()

		// THE WRITER HOLDS ONE, waiting for the connection, and the other waits for it.
		if n := len(s.control); n != 1 {
			t.Fatalf("five pings sent and five ticks left %d frames queued, want one behind the writer's", n)
		}

		frames := make(chan frame, 8)

		go func() {
			for {
				f, err := readFrame(b)
				if err != nil {
					close(frames)

					return
				}

				frames <- f
			}
		}()

		<-s.wlock
		synctest.Wait()

		var pings, pongs int

		for len(frames) > 0 {
			f := <-frames

			switch f.kind {
			case typePing:
				pings++
			case typePong:
				pongs++
			}
		}

		if pings != 1 || pongs != 1 {
			t.Errorf("the held writer wrote %d pings and %d pongs, want one of each", pings, pongs)
		}

		_ = s.Close()
		_ = b.Close()
	})
}
