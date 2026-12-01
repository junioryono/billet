package mux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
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
func pair(t *testing.T, h Handler) (*Session, *Session) {
	t.Helper()

	a, b := net.Pipe()
	opener := Open(t.Context(), a, Options{})
	acceptor := Accept(t.Context(), b, Options{}, h)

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

	opener, _ := pair(t, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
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
	big := bytes.Repeat([]byte("0123456789abcdef"), Window/8)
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

	opener, _ := pair(t, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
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
	if !errors.As(err, &r) || r.Code != RefuseUnavailable || r.Reason != "" {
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

	opener, _ := pair(t, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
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

// EVERY STREAM UP TO THE BOUND IS CARRIED AT ONCE: all of them held open together, each
// carrying its own bytes while the others do.
func TestEveryStreamUpToTheBoundIsCarried(t *testing.T) {
	t.Parallel()

	opener, acceptor := pair(t, echoHandler)

	// OPENED ONE BY ONE, since the accepting side answers a bounded number of opens at
	// once (TestTheOpeningBoundIsHeld), and HELD, so all of them coexist.
	streams := make([]*Stream, DefaultMaxStreams)

	for i := range streams {
		st, err := opener.Open(t.Context(), nil)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}

		streams[i] = st
	}

	if n := acceptor.Streams(); n != DefaultMaxStreams {
		t.Fatalf("the accepting side holds %d streams, want %d", n, DefaultMaxStreams)
	}

	var wg sync.WaitGroup

	errs := make(chan error, DefaultMaxStreams)

	for i, st := range streams {
		wg.Go(func() {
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

// THE OPENS BEING ANSWERED ARE BOUNDED: with as many handlers still reaching their guests
// as the accepting side allows, the next open is refused as busy at once, and an open is
// taken again once one of them has answered.
func TestTheOpeningBoundIsHeld(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	reaching := make(chan struct{}, 2)

	a, b := net.Pipe()
	opener := Open(t.Context(), a, Options{})
	acceptor := Accept(t.Context(), b, Options{MaxOpening: 2}, func(_ context.Context, open []byte) (io.ReadWriteCloser,
		error,
	) {
		if string(open) == "slow" {
			reaching <- struct{}{}
			<-release
		}

		return echo(), nil
	})

	t.Cleanup(func() {
		_ = opener.Close()
		_ = acceptor.Close()
	})

	answered := make(chan error, 2)

	for range 2 {
		go func() {
			_, err := opener.Open(t.Context(), []byte("slow"))
			answered <- err
		}()
	}

	<-reaching
	<-reaching

	if _, err := opener.Open(t.Context(), []byte("quick")); err == nil {
		t.Fatal("an open past the opening bound was answered")
	} else if r, ok := errors.AsType[*Refusal](err); !ok || r.Code != RefuseBusy {
		t.Fatalf("an open past the opening bound answered %v, want busy", err)
	}

	close(release)

	for range 2 {
		if err := <-answered; err != nil {
			t.Fatalf("a slow open: %v", err)
		}
	}

	st, err := opener.Open(t.Context(), []byte("quick"))
	if err != nil {
		t.Fatalf("an open once the slow ones answered: %v", err)
	}

	_ = st.Close()
}

// AN OPEN ITS OPENER STOPPED WAITING FOR closes what the handler reached, or a guest's
// terminal stays open with nobody at the other end; and the channel goes on carrying the
// next open.
func TestACancelledOpenClosesWhatItReached(t *testing.T) {
	t.Parallel()

	reaching := make(chan struct{})
	closed := make(chan struct{})

	opener, _ := pair(t, func(ctx context.Context, open []byte) (io.ReadWriteCloser, error) {
		if string(open) != "slow" {
			return echo(), nil
		}

		close(reaching)

		// THE RESET HAS ARRIVED when the handler's context ends, so what it reaches after
		// that is what the cancelled stream has to dispose of.
		<-ctx.Done()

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
		_, err := opener.Open(ctx, []byte("slow"))
		opened <- err
	}()

	<-reaching
	cancel()

	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled open answered %v", err)
	}

	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("what the handler reached was never closed")
	}

	st, err := opener.Open(t.Context(), []byte("next"))
	if err != nil {
		t.Fatalf("the open after a cancelled one: %v", err)
	}
	defer st.Close()

	roundTrip(t, st, "still carried")
}

// THE FAR END GOING ENDS THE STREAM AFTER ITS LAST BYTES, which are still read: a
// guest's last output before it exits is the part a person most wants.
func TestTheFarEndGoingIsReadAfterItsLastBytes(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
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

	// THE END OF WHAT IT SENT IS A HALF-CLOSE, so a write may still be taken; a far end
	// that went both ways fails the next write it is given, and the stream is reset as
	// lost rather than read as whole.
	deadline := time.Now().Add(10 * time.Second)

	for {
		_, err := st.Write([]byte("x"))
		if r, ok := errors.AsType[*ResetError](err); ok && r.Code == ResetLost {
			break
		}

		if err != nil {
			t.Fatalf("a write after the far end went: %v, want a reset as lost", err)
		}

		if time.Now().After(deadline) {
			t.Fatal("writes after the far end went were taken for ever")
		}

		time.Sleep(time.Millisecond)
	}
}

func TestAClosedSessionEndsItsStreams(t *testing.T) {
	t.Parallel()

	opener, acceptor := pair(t, echoHandler)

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

	opener, acceptor := pair(t, echoHandler)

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
			for range Window/MaxPayload + 1 {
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
	// Written whole before anything else, then a ping: the opener reads frames in order, so
	// its pong proves it dispatched the answer and the channel lived through it.
	waitFor(t, func() bool { return opener.Streams() == 0 })
	writeRaw(b, typeAccept, open.id, nil)
	writeRaw(b, typePing, 0, []byte{0, 0, 0, 0, 0, 0, 0, 7})

	pong, err := readFrame(b)
	if err != nil || pong.kind != typePong || pong.payload[7] != 7 {
		t.Fatalf("after an answer crossing a cancellation the peer read %+v, %v; want its ping's pong", pong, err)
	}

	if err := opener.Err(); err != nil {
		t.Fatalf("an answer crossing a cancellation ended the channel: %v", err)
	}

	go func() { ignore(io.Copy(io.Discard, b)) }()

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

	// A STREAM THE FRAME MAY NAME, so only its length can be what refuses it.
	head := make([]byte, headerSize)
	head[0] = typeData
	binary.BigEndian.PutUint32(head[1:], 7)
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

// A PEER THAT ANSWERS KEEPS THE SESSION, however long nothing else is said: a peer that
// sends nothing of its own and only answers each ping with its pong, so the pong is what
// keeps it.
func TestAPeerThatAnswersPingsKeepsTheSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		opener := Open(t.Context(), a, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second})

		var pongs atomic.Int64

		go func() {
			for {
				f, err := readFrame(b)
				if err != nil {
					return
				}

				if f.kind == typePing {
					writeRaw(b, typePong, 0, f.payload)
					pongs.Add(1)
				}
			}
		}()

		time.Sleep(time.Minute)
		synctest.Wait()

		if err := opener.Err(); err != nil {
			t.Errorf("a session whose peer answered every ping ended: %v", err)
		}

		if pongs.Load() < 50 {
			t.Errorf("the peer answered %d pings in a minute of one a second", pongs.Load())
		}

		_ = opener.Close()
		_ = b.Close()
	})
}

// A PEER THAT TALKS BUT NEVER READS ENDS THE SESSION: hearing it says nothing of whether
// the session's own writes get anywhere, and a write that makes no progress is found.
func TestAPeerThatNeverReadsEndsTheSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		s := Open(t.Context(), a, Options{PingEvery: time.Second, DeadAfter: 3 * time.Second})

		stop := make(chan struct{})
		defer close(stop)

		// IT PINGS EVERY HALF SECOND, so the session always hears it, and reads nothing,
		// so the session's first write, its own ping or the pong, never finishes.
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

		time.Sleep(10 * time.Second)
		synctest.Wait()

		select {
		case <-s.Done():
		default:
			t.Fatal("a session whose writes made no progress outlived its bound")
		}

		if !errors.Is(s.Err(), ErrDead) {
			t.Errorf("the session ended with %v, want ErrDead", s.Err())
		}

		_ = b.Close()
	})
}

// A FAR END THAT ANSWERS ONLY ONCE IT HAS READ EVERYTHING STILL ANSWERS: the opener's
// half-close reaches it as a half-close, and the answer comes back.
func TestAHalfCloseReachesTheFarEnd(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := halfClosingPipe()

		go func() {
			defer far.Close()

			got, err := io.ReadAll(far)
			if err != nil {
				return
			}

			ignore(far.Write([]byte("read " + strconv.Itoa(len(got)) + " bytes")))
		}()

		return near, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Write([]byte("the whole request")); err != nil {
		t.Fatal(err)
	}

	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		got []byte
		err error
	}

	answered := make(chan answer, 1)

	go func() {
		got, err := io.ReadAll(st)
		answered <- answer{got, err}
	}()

	select {
	case a := <-answered:
		if a.err != nil || string(a.got) != "read 17 bytes" {
			t.Fatalf("after a half-close the far end answered %q, %v", a.got, a.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the far end never answered: the half-close did not reach it")
	}
}

// halfClosingPipe is a pair of in-memory connections whose writer can say it will send
// nothing more, as a TCP connection's can: net.Pipe cannot.
func halfClosingPipe() (*halfConn, *halfConn) {
	aR, bW := io.Pipe()
	bR, aW := io.Pipe()

	return &halfConn{r: aR, w: aW}, &halfConn{r: bR, w: bW}
}

type halfConn struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (c *halfConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *halfConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *halfConn) CloseWrite() error           { return c.w.Close() }

func (c *halfConn) Close() error {
	_ = c.w.Close()

	return c.r.Close()
}

// A NORMAL CLOSE STILL DELIVERS WHAT WAS WRITTEN BEFORE IT: a person's last keystrokes,
// or a request followed by a close, reach the far end before it is closed.
func TestANormalCloseDeliversTheLastBytes(t *testing.T) {
	t.Parallel()

	got := make(chan string, 1)

	opener, _ := pair(t, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()

		go func() {
			defer far.Close()

			all, _ := io.ReadAll(far) //nolint:errcheck // a close reads as the end, and what came before it is what is checked
			got <- string(all)
		}()

		return near, nil
	})

	st, err := opener.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.Write([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}

	_ = st.Close()

	select {
	case s := <-got:
		if s != "exit\n" {
			t.Errorf("the far end read %q before the close, want the last bytes", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the far end was never closed")
	}
}

// A HANDLER THAT PANICS COSTS ITS OPEN AND NOTHING ELSE: the open is refused as
// unavailable, saying nothing of the panic, and the channel carries the next one.
func TestAPanickingHandlerCostsOnlyItsOpen(t *testing.T) {
	t.Parallel()

	opener, _ := pair(t, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
		if string(open) == "panic" {
			panic("a secret the provider held")
		}

		return echo(), nil
	})

	_, err := opener.Open(t.Context(), []byte("panic"))

	r, ok := errors.AsType[*Refusal](err)
	if !ok || r.Code != RefuseUnavailable || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a panicking handler's open answered %v", err)
	}

	st, err := opener.Open(t.Context(), []byte("echo"))
	if err != nil {
		t.Fatalf("the open after a panic: %v", err)
	}
	defer st.Close()

	roundTrip(t, st, "still here")
}

// THE FRAME LAYOUT IS PINNED BY LITERAL BYTES, apart from the constants that write it,
// because a node and a plane of different builds must read each other's frames.
func TestTheFrameLayoutIsPinned(t *testing.T) {
	t.Parallel()

	a, b := net.Pipe()
	s := Open(t.Context(), a, Options{})

	t.Cleanup(func() {
		_ = s.Close()
		_ = b.Close()
	})

	go func() { ignore(0, s.writeFrame(nil, typeData, 0x01020304, []byte("hi"))) }()

	got := make([]byte, 11)
	if _, err := io.ReadFull(b, got); err != nil {
		t.Fatal(err)
	}

	if want := []byte{4, 1, 2, 3, 4, 0, 0, 0, 2, 'h', 'i'}; !bytes.Equal(got, want) {
		t.Errorf("a data frame is % x, want % x", got, want)
	}

	for name, pair := range map[string][2]byte{
		"open": {typeOpen, 1}, "accept": {typeAccept, 2}, "refuse": {typeRefuse, 3}, "data": {typeData, 4},
		"window": {typeWindow, 5}, "close": {typeClose, 6}, "reset": {typeReset, 7}, "ping": {typePing, 8},
		"pong": {typePong, 9}, "goaway": {typeGoAway, 10},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s is type %d, pinned as %d", name, pair[0], pair[1])
		}
	}

	if Window != 128<<10 {
		t.Errorf("the window is %d, pinned as %d: both sides start their peer's credit from it", Window, 128<<10)
	}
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
