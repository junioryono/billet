package nodeplane

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
)

// nodeSide is a node's end of a relay channel: it accepts every stream with an echo, and
// counts what it was asked.
type nodeSide struct {
	session *mux.Session
	opened  chan []byte
}

func dialled(t *testing.T) (*mux.Session, *nodeSide) {
	t.Helper()

	a, b := net.Pipe()
	n := &nodeSide{opened: make(chan []byte, 16)}
	n.session = mux.Accept(t.Context(), b, mux.Options{}, func(_ context.Context, open []byte) (io.ReadWriteCloser, error) {
		n.opened <- open

		near, far := net.Pipe()

		go func() {
			defer far.Close()

			_, _ = io.Copy(far, far) //nolint:errcheck // the far end's own reads are what each test checks
		}()

		return near, nil
	})

	plane := mux.Open(t.Context(), a, mux.Options{})

	t.Cleanup(func() {
		_ = plane.Close()
		_ = n.session.Close()
	})

	return plane, n
}

var interactive = channelKey{node: "n1", class: "interactive"}

// A CHANNEL IS ANSWERED ONLY FOR THE PROCESS THAT DIALLED IT: a superseded process reaches
// only what it held, and a stream is not one, so its channel is closed when found.
func TestAChannelIsOnlyThePlaneOfItsOwnProcess(t *testing.T) {
	t.Parallel()

	var b channelBook

	old, _ := dialled(t)
	b.install(interactive, "incarnation-1", old)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, err := b.current(ctx, interactive, "incarnation-2"); err == nil {
		t.Fatal("another process's channel was answered")
	}

	select {
	case <-old.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a superseded process's channel was left open")
	}

	fresh, _ := dialled(t)
	b.install(interactive, "incarnation-2", fresh)

	got, err := b.current(t.Context(), interactive, "incarnation-2")
	if err != nil || got != fresh {
		t.Fatalf("the current process's channel answered %v, %v", got, err)
	}
}

// AN OPEN WAITS FOR A CHANNEL THAT IS COMING, and stops waiting the moment it arrives.
func TestAnOpenWaitsForAChannelBeingDialled(t *testing.T) {
	t.Parallel()

	var b channelBook

	s, _ := dialled(t)

	answered := make(chan error, 1)

	go func() {
		got, err := b.current(t.Context(), interactive, "incarnation-1")
		if err == nil && got != s {
			err = errors.New("another session was answered")
		}

		answered <- err
	}()

	time.Sleep(50 * time.Millisecond)
	b.install(interactive, "incarnation-1", s)

	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(channelWait / 2):
		t.Fatal("the open waited past the channel's arrival")
	}
}

// A CHANNEL DIALLED AGAIN REPLACES THE OLD ONE FOR NEW OPENS, and the old one carries what
// it carries until its last stream ends: a person's terminal is not cut because the node
// dialled again.
func TestAReplacedChannelDrainsBeforeItCloses(t *testing.T) {
	t.Parallel()

	var b channelBook

	old, _ := dialled(t)
	b.install(interactive, "incarnation-1", old)

	stream, err := old.Open(t.Context(), []byte("a terminal"))
	if err != nil {
		t.Fatal(err)
	}

	fresh, _ := dialled(t)
	b.install(interactive, "incarnation-1", fresh)

	if got, err := b.current(t.Context(), interactive, "incarnation-1"); err != nil || got != fresh {
		t.Fatalf("a new open went to %v, %v; want the new channel", got, err)
	}

	if _, err := stream.Write([]byte("still here")); err != nil {
		t.Fatalf("the old channel's stream was cut: %v", err)
	}

	back := make([]byte, len("still here"))
	if _, err := io.ReadFull(stream, back); err != nil {
		t.Fatalf("the old channel's stream stopped answering: %v", err)
	}

	select {
	case <-old.Done():
		t.Fatal("the old channel closed under an open stream")
	default:
	}

	_ = stream.Close()

	select {
	case <-old.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the old channel outlived its last stream")
	}
}

// A CHANNEL THAT ENDS IS FORGOTTEN, so an open waits for the next one rather than failing
// on a closed session.
func TestAnEndedChannelIsForgotten(t *testing.T) {
	t.Parallel()

	var b channelBook

	s, n := dialled(t)
	b.install(interactive, "incarnation-1", s)

	_ = n.session.Close()

	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()

		return b.channels[interactive] == nil
	})
}

// A NODE'S REFUSAL IS ANSWERED BY ITS SENTINEL, and a code this plane does not know is
// could-not-tell rather than any particular no.
func TestEveryRefusalCodeHasItsSentinel(t *testing.T) {
	t.Parallel()

	for code, want := range map[string]error{
		nodeapi.StreamNotFound:     ErrStreamNotFound,
		nodeapi.StreamNotPermitted: ErrStreamNotPermitted,
		nodeapi.StreamNoListener:   ErrStreamNoListener,
		nodeapi.StreamNotRunning:   ErrStreamNotRunning,
		nodeapi.StreamUnknownKind:  ErrStreamUnknownKind,
		nodeapi.StreamUnavailable:  ErrStreamUnavailable,
		mux.RefuseBusy:             ErrStreamBusy,
		"something newer":          ErrStreamUnavailable,
	} {
		err := refusedBy("n1", &mux.Refusal{Code: code, Reason: "why"})
		if !errors.Is(err, want) {
			t.Errorf("%s answered %v, want %v", code, err, want)
		}

		for other, sentinel := range refusalSentinels {
			if !errors.Is(sentinel, want) && errors.Is(err, sentinel) {
				t.Errorf("%s answered %v, which is also %s's", code, err, other)
			}
		}
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}

		time.Sleep(time.Millisecond)
	}
}
