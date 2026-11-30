package mux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// echo is a far end that writes back what it reads, until either end closes.
func echo() io.ReadWriteCloser {
	near, far := net.Pipe()

	go func() {
		defer far.Close()

		ignore(io.Copy(far, far))
	}()

	return near
}

func echoHandler(context.Context, []byte) (io.ReadWriteCloser, error) { return echo(), nil }

// pair is an opening and an accepting session over one in-memory connection.
func pair(t *testing.T, opts Options, h Handler) (*Session, *Session) {
	t.Helper()

	a, b := net.Pipe()
	opener := Open(t.Context(), a, opts)
	acceptor := Accept(t.Context(), b, opts, h)

	t.Cleanup(func() {
		_ = opener.Close()
		_ = acceptor.Close()
		acceptor.Wait()
	})

	return opener, acceptor
}

func roundTrip(t *testing.T, st *Stream, msg string) {
	t.Helper()

	if _, err := st.Write([]byte(msg)); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}

	got := make([]byte, len(msg))
	if _, err := io.ReadFull(st, got); err != nil {
		t.Fatalf("read back %q: %v", msg, err)
	}

	if string(got) != msg {
		t.Fatalf("read back %q, want %q", got, msg)
	}
}

func TestAnOpenedStreamCarriesBytesBothWays(t *testing.T) {
	t.Parallel()

	var named []byte

	opener, _ := pair(t, Options{}, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
		named = append([]byte(nil), open...)

		return echo(), nil
	})

	st, err := opener.Open(t.Context(), []byte(`{"kind":"job-terminal"}`))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	roundTrip(t, st, "hello")

	if string(named) != `{"kind":"job-terminal"}` {
		t.Errorf("the handler was given %q", named)
	}

	// MORE THAN A WINDOW, in one write, so the grant has to come back for it to finish.
	big := bytes.Repeat([]byte("0123456789abcdef"), DefaultWindow/8)
	done := make(chan error, 1)

	go func() {
		_, err := st.Write(big)
		done <- err
	}()

	got := make([]byte, len(big))
	if _, err := io.ReadFull(st, got); err != nil {
		t.Fatalf("read back two windows: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("write two windows: %v", err)
	}

	if !bytes.Equal(got, big) {
		t.Fatal("two windows came back changed")
	}
}

// A REFUSAL SAYS ITS CODE AND REASON, and an error that is not a Refusal says nothing
// of what it was, because a handler's error can quote what it reached.
func TestARefusalCarriesItsCodeAndNothingElse(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, Options{}, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
		if string(open) == "typed" {
			return nil, &Refusal{Code: "not_permitted", Reason: "port 22 is not a preview port\x1b[2J"}
		}

		return nil, errors.New("secret the guest wrote")
	})

	_, err := opener.Open(t.Context(), []byte("typed"))

	var r *Refusal
	if !errors.As(err, &r) || r.Code != "not_permitted" || r.Reason != "port 22 is not a preview port?[2J" {
		t.Fatalf("a typed refusal reads %#v (%v)", r, err)
	}

	_, err = opener.Open(t.Context(), []byte("untyped"))
	if !errors.As(err, &r) || r.Code != refuseInternal || r.Reason != "" {
		t.Fatalf("an untyped error reads %#v (%v)", r, err)
	}

	if strings.Contains(err.Error(), "secret") {
		t.Errorf("an untyped error crossed the channel: %v", err)
	}

	if n := opener.Streams(); n != 0 {
		t.Errorf("%d streams are still held after two refusals", n)
	}
}

// A STALLED STREAM HOLDS UP NOBODY ELSE: its far end never reads, so its writer runs
// out of credit and waits, and the stream beside it goes on answering.
func TestAStalledStreamDoesNotHoldUpAnother(t *testing.T) {
	t.Parallel()

	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })

	opener, _ := pair(t, Options{Window: 32 << 10}, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
		if string(open) == "stall" {
			near, far := net.Pipe()

			go func() {
				<-stalled
				_ = far.Close()
			}()

			return near, nil
		}

		return echo(), nil
	})

	slow, err := opener.Open(t.Context(), []byte("stall"))
	if err != nil {
		t.Fatalf("open the stalled stream: %v", err)
	}
	defer slow.Close()

	wrote := make(chan error, 1)

	go func() {
		_, err := slow.Write(make([]byte, 1<<20))
		wrote <- err
	}()

	// THE STALL IS REAL before the other stream is tried: the writer has spent its
	// credit and is waiting for a grant that will not come.
	waitFor(t, func() bool {
		slow.mu.Lock()
		defer slow.mu.Unlock()

		return slow.sendWindow == 0
	})

	fast, err := opener.Open(t.Context(), []byte("echo"))
	if err != nil {
		t.Fatalf("open beside a stalled stream: %v", err)
	}
	defer fast.Close()

	roundTrip(t, fast, "still answering")

	select {
	case err := <-wrote:
		t.Fatalf("the stalled write finished (%v)", err)
	default:
	}
}

func TestEveryStreamUpToTheBoundIsCarried(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, Options{}, echoHandler)

	var wg sync.WaitGroup

	errs := make(chan error, DefaultMaxStreams)

	for i := range DefaultMaxStreams {
		wg.Go(func() {
			st, err := opener.Open(t.Context(), nil)
			if err != nil {
				errs <- fmt.Errorf("open %d: %w (session: %w)", i, err, opener.Err())

				return
			}
			defer st.Close()

			msg := []byte(fmt.Sprintf("stream %d says hello", i))
			if _, err := st.Write(msg); err != nil {
				errs <- err

				return
			}

			got := make([]byte, len(msg))
			if _, err := io.ReadFull(st, got); err != nil || !bytes.Equal(got, msg) {
				errs <- fmt.Errorf("stream %d read %q, %w", i, got, err)
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

// THE BOUND IS HELD ON BOTH SIDES: the opener refuses itself past its own, and an
// acceptor with a smaller one refuses the opener as busy.
func TestTheStreamBoundIsHeld(t *testing.T) {
	t.Parallel()

	bounded := func(t *testing.T, opener, acceptor int) *Session {
		t.Helper()

		a, b := net.Pipe()
		o := Open(t.Context(), a, Options{MaxStreams: opener})
		acc := Accept(t.Context(), b, Options{MaxStreams: acceptor}, echoHandler)

		t.Cleanup(func() {
			_ = o.Close()
			_ = acc.Close()
		})

		for range min(opener, acceptor) {
			if _, err := o.Open(t.Context(), nil); err != nil {
				t.Fatalf("an open within the bound: %v", err)
			}
		}

		return o
	}

	t.Run("the acceptor's", func(t *testing.T) {
		t.Parallel()

		o := bounded(t, 3, 2)

		var r *Refusal
		if _, err := o.Open(t.Context(), nil); !errors.As(err, &r) || r.Code != RefuseBusy {
			t.Fatalf("an open past the acceptor's bound: %v", err)
		}
	})

	t.Run("the opener's", func(t *testing.T) {
		t.Parallel()

		o := bounded(t, 2, 3)

		if _, err := o.Open(t.Context(), nil); !errors.Is(err, ErrTooManyStreams) {
			t.Fatalf("an open past the opener's own bound: %v", err)
		}
	})
}

// AN OPEN ITS OPENER STOPPED WAITING FOR closes what the handler reached, or a guest's
// terminal stays open with nobody at the other end.
func TestACancelledOpenClosesWhatItReached(t *testing.T) {
	t.Parallel()

	reaching := make(chan struct{})
	release := make(chan struct{})
	closed := make(chan struct{})

	opener, _ := pair(t, Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		close(reaching)
		<-release

		near, far := net.Pipe()

		go func() {
			ignore(io.Copy(io.Discard, far))
			close(closed)
		}()

		return near, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	opened := make(chan error, 1)

	go func() {
		_, err := opener.Open(ctx, nil)
		opened <- err
	}()

	<-reaching
	cancel()

	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled open answered %v", err)
	}

	// THE RESET HAS ARRIVED before the handler returns, so the handler's answer is the
	// one the cancelled stream has to dispose of.
	waitFor(t, func() bool { return opener.Streams() == 0 })
	close(release)

	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("what the handler reached was never closed")
	}
}

// THE FAR END GOING ENDS THE STREAM AFTER ITS LAST BYTES, which are still read: a
// guest's last output before it exits is the part a person most wants.
func TestTheFarEndGoingIsReadAfterItsLastBytes(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()

		go func() {
			ignore(far.Write([]byte("goodbye")))
			_ = far.Close()
		}()

		return near, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(st)
	if err != nil || string(got) != "goodbye" {
		t.Fatalf("read %q, %v; want the last bytes and then the end", got, err)
	}

	if _, err := st.Write([]byte("x")); !errors.Is(err, ErrStreamClosed) {
		t.Errorf("a write after the far end went: %v", err)
	}
}

func TestAClosedSessionEndsItsStreams(t *testing.T) {
	t.Parallel()

	opener, acceptor := pair(t, Options{}, echoHandler)

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	_ = acceptor.Close()

	if _, err := io.ReadAll(st); !errors.Is(err, ErrClosed) {
		t.Fatalf("a stream on a closed session reads %v", err)
	}

	<-opener.Done()

	if _, err := opener.Open(t.Context(), nil); !errors.Is(err, ErrClosed) {
		t.Errorf("an open on a closed session: %v", err)
	}
}

func TestGoingAwayRefusesNewOpensAndKeepsOpenOnes(t *testing.T) {
	t.Parallel()

	opener, acceptor := pair(t, Options{}, echoHandler)

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	acceptor.GoAway()
	waitFor(t, opener.Draining)

	if _, err := opener.Open(t.Context(), nil); !errors.Is(err, ErrGoingAway) {
		t.Fatalf("an open after GOAWAY: %v", err)
	}

	roundTrip(t, st, "still here")
}

// raw is the accepting side's connection, driven by hand, for what a well-behaved
// opener never sends.
func raw(t *testing.T, h Handler) (net.Conn, *Session) {
	t.Helper()

	a, b := net.Pipe()
	acceptor := Accept(t.Context(), b, Options{}, h)

	t.Cleanup(func() {
		_ = a.Close()
		_ = acceptor.Close()
	})

	// THE ACCEPTOR'S ANSWERS ARE READ AND DROPPED, so its writes never block the test.
	go func() { ignore(io.Copy(io.Discard, a)) }()

	return a, acceptor
}

func writeRaw(c net.Conn, kind byte, id uint32, payload []byte) {
	buf := make([]byte, headerSize+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:], id)
	binary.BigEndian.PutUint32(buf[5:], uint32(len(payload)))
	copy(buf[headerSize:], payload)

	ignore(c.Write(buf))
}

// A BROKEN PEER ENDS THE SESSION with ErrProtocol, whatever it broke.
func TestABrokenPeerEndsTheSession(t *testing.T) {
	t.Parallel()

	for name, send := range map[string]func(net.Conn){
		"an id used twice": func(c net.Conn) {
			writeRaw(c, typeOpen, 5, nil)
			writeRaw(c, typeOpen, 5, nil)
		},
		"an id below the last": func(c net.Conn) {
			writeRaw(c, typeOpen, 5, nil)
			writeRaw(c, typeOpen, 4, nil)
		},
		"stream zero": func(c net.Conn) { writeRaw(c, typeOpen, 0, nil) },
		"a type nobody writes": func(c net.Conn) {
			writeRaw(c, 99, 1, nil)
		},
		"an open past its bound": func(c net.Conn) {
			writeRaw(c, typeOpen, 1, make([]byte, MaxOpen+1))
		},
		"an accept sent to the acceptor": func(c net.Conn) {
			writeRaw(c, typeOpen, 1, nil)
			writeRaw(c, typeAccept, 1, nil)
		},
		"more data than was granted": func(c net.Conn) {
			writeRaw(c, typeOpen, 1, nil)
			for range DefaultWindow/MaxPayload + 1 {
				writeRaw(c, typeData, 1, make([]byte, MaxPayload))
			}
		},
		"a ping of the wrong size": func(c net.Conn) {
			writeRaw(c, typePing, 0, []byte{1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A FAR END THAT NEVER READS, so nothing the peer sends is consumed and its
			// credit is never given back.
			c, acceptor := raw(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
				near, far := net.Pipe()
				t.Cleanup(func() { _ = far.Close() })

				return near, nil
			})
			send(c)

			select {
			case <-acceptor.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the session did not end")
			}

			if err := acceptor.Err(); !errors.Is(err, ErrProtocol) {
				t.Errorf("the session ended with %v, want ErrProtocol", err)
			}
		})
	}
}

// AN ANSWER CROSSING A CANCELLATION IS NOT A BROKEN PEER: the accepting side accepted an open
// the opener had already given up on and forgotten, and the reset that cancelled it is on its
// way. Ending the channel for it would end every person's terminal on the node. An answer to
// an open never made still is a broken peer.
func TestAnAnswerCrossingACancellationKeepsTheChannel(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	opener := Open(t.Context(), a, Options{})

	t.Cleanup(func() {
		_ = opener.Close()
		_ = b.Close()
	})

	ctx, cancel := context.WithCancel(t.Context())
	opened := make(chan error, 1)

	go func() {
		_, err := opener.Open(ctx, []byte("a terminal"))
		opened <- err
	}()

	open, err := readFrame(b)
	if err != nil || open.kind != typeOpen {
		t.Fatalf("the peer read %+v, %v; want the open", open, err)
	}

	cancel()

	// READ BEFORE THE OPEN RETURNS: the reset is written as it gives up, and a pipe's write
	// waits for its reader.
	reset, err := readFrame(b)
	if err != nil || reset.kind != typeReset || reset.id != open.id {
		t.Fatalf("the peer read %+v, %v; want the open's reset", reset, err)
	}

	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled open answered %v", err)
	}

	// THE ORDERING THE TEST IS ABOUT: the answer arrives after the opener forgot the stream.
	waitFor(t, func() bool { return opener.Streams() == 0 })
	go writeRaw(b, typeAccept, open.id, nil)

	go func() { ignore(io.Copy(io.Discard, b)) }()

	time.Sleep(100 * time.Millisecond)

	if err := opener.Err(); err != nil {
		t.Fatalf("an answer crossing a cancellation ended the channel: %v", err)
	}

	writeRaw(b, typeAccept, open.id+41, nil)

	select {
	case <-opener.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("an answer to an open never made did not end the channel")
	}

	if !errors.Is(opener.Err(), ErrProtocol) {
		t.Errorf("an answer to an open never made ended the channel with %v", opener.Err())
	}
}

// A HEADER IS JUDGED BEFORE ITS PAYLOAD IS ALLOCATED: a length past the bound is
// refused with nothing more read.
func TestAFramePastItsBoundIsRefusedBeforeItIsRead(t *testing.T) {
	t.Parallel()

	head := make([]byte, headerSize)
	head[0] = typeData
	binary.BigEndian.PutUint32(head[5:], 1<<31)

	var read atomic.Int64

	r := io.MultiReader(bytes.NewReader(head), readerFunc(func(p []byte) (int, error) {
		read.Add(int64(len(p)))

		return len(p), nil
	}))

	if _, err := readFrame(r); !errors.Is(err, ErrProtocol) {
		t.Fatalf("a frame claiming 2 GiB: %v", err)
	}

	if read.Load() != 0 {
		t.Errorf("%d bytes past the header were read", read.Load())
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A PEER THAT GOES SILENT ENDS THE SESSION, even one that stopped reading, whose
// ping the session cannot send.
func TestASilentPeerEndsTheSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer b.Close()

		s := Open(t.Context(), a, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second})

		time.Sleep(5 * time.Second)
		synctest.Wait()

		select {
		case <-s.Done():
		default:
			t.Fatal("the session outlived its peer's silence")
		}

		if !errors.Is(s.Err(), ErrDead) {
			t.Errorf("the session ended with %v, want ErrDead", s.Err())
		}
	})
}

// A PEER THAT ANSWERS KEEPS THE SESSION, however long nothing else is said.
func TestAPeerThatAnswersPingsKeepsTheSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		opener := Open(t.Context(), a, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second})
		acceptor := Accept(t.Context(), b, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second}, echoHandler)

		time.Sleep(time.Minute)
		synctest.Wait()

		if err := opener.Err(); err != nil {
			t.Errorf("the opener ended: %v", err)
		}

		if err := acceptor.Err(); err != nil {
			t.Errorf("the acceptor ended: %v", err)
		}

		_ = opener.Close()
		_ = acceptor.Close()
	})
}

// ignore discards what a write or a copy answered: the test's own read at the other end
// is what is checked.
func ignore(int64OrInt any, _ error) { _ = int64OrInt }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}

		time.Sleep(time.Millisecond)
	}
}
