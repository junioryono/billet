package nodeplane

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
)

// nodeSide is a node's end of a relay channel: it accepts every stream with an echo.
type nodeSide struct {
	session *mux.Session
}

func dialled(t *testing.T, incarnation string) (*channel, *nodeSide) {
	t.Helper()

	a, b := net.Pipe()
	n := &nodeSide{}
	n.session = mux.Accept(t.Context(), b, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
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

	return &channel{incarnation: incarnation, session: plane, admit: func(context.Context) error { return nil }}, n
}

var interactive = channelKey{node: "n1", class: "interactive"}

// registeredAs is a node whose registered process the test sets.
type registeredAs struct {
	mu          sync.Mutex
	incarnation string
}

func (r *registeredAs) set(incarnation string) {
	r.mu.Lock()
	r.incarnation = incarnation
	r.mu.Unlock()
}

func (r *registeredAs) get() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.incarnation, r.incarnation != ""
}

// parked waits until a caller of current is waiting: it is what made the change signal.
func parked(t *testing.T, b *channelBook) {
	t.Helper()

	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()

		return b.changed != nil
	})
}

// A CHANNEL IS ANSWERED ONLY FOR THE PROCESS REGISTERED NOW: a superseded process reaches
// only what it held, and a stream is not one, so its channel is closed when found.
func TestAChannelIsOnlyThePlaneOfItsOwnProcess(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-2"}

	old, _ := dialled(t, "incarnation-1")
	b.install(interactive, old)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, err := b.current(ctx, interactive, reg.get); err == nil {
		t.Fatal("another process's channel was answered")
	}

	select {
	case <-old.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a superseded process's channel was left open")
	}

	fresh, _ := dialled(t, "incarnation-2")
	b.install(interactive, fresh)

	got, err := b.current(t.Context(), interactive, reg.get)
	if err != nil || got != fresh {
		t.Fatalf("the registered process's channel answered %v, %v", got, err)
	}
}

// AN OPEN THAT BEGAN BEFORE THE NODE REGISTERED AGAIN NEVER CLOSES THE NEW PROCESS'S
// CHANNEL: it reads which process is registered on every pass, so it finds the successor's
// channel as the one to open on, not as a stale one to close.
func TestAStaleOpenNeverClosesTheSuccessorsChannel(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	answered := make(chan *channel, 1)

	go func() {
		got, err := b.current(t.Context(), interactive, reg.get)
		if err != nil {
			t.Errorf("the open waiting across a registration: %v", err)
		}

		answered <- got
	}()

	parked(t, &b)
	reg.set("incarnation-2")

	successor, _ := dialled(t, "incarnation-2")
	b.install(interactive, successor)

	if got := <-answered; got != successor {
		t.Fatalf("the waiter answered %v, want the successor's channel", got)
	}

	if err := successor.session.Err(); err != nil {
		t.Fatalf("the successor's channel was ended by a stale open: %v", err)
	}
}

// AN OPEN WAITS FOR A CHANNEL THAT IS COMING, and stops waiting the moment it arrives.
func TestAnOpenWaitsForAChannelBeingDialled(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}
	c, _ := dialled(t, "incarnation-1")

	answered := make(chan error, 1)

	go func() {
		got, err := b.current(t.Context(), interactive, reg.get)
		if err == nil && got != c {
			err = errors.New("another channel was answered")
		}

		answered <- err
	}()

	// THE WAITER IS PARKED before the channel arrives, or this proves nothing about the
	// wait.
	parked(t, &b)
	b.install(interactive, c)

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
// it carries, past its retirement's checks, until its last stream ends: a person's terminal
// is not cut because the node dialled again.
func TestAReplacedChannelDrainsBeforeItCloses(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	old, _ := dialled(t, "incarnation-1")
	b.install(interactive, old)

	stream, err := old.session.Open(t.Context(), []byte("a terminal"))
	if err != nil {
		t.Fatal(err)
	}

	fresh, _ := dialled(t, "incarnation-1")
	b.install(interactive, fresh)

	if got, err := b.current(t.Context(), interactive, reg.get); err != nil || got != fresh {
		t.Fatalf("a new open went to %v, %v; want the new channel", got, err)
	}

	// PAST TWO OF THE RETIREMENT'S CHECKS, a second apart.
	time.Sleep(2500 * time.Millisecond)

	if _, err := stream.Write([]byte("still here")); err != nil {
		t.Fatalf("the old channel's stream was cut: %v", err)
	}

	back := make([]byte, len("still here"))
	if _, err := io.ReadFull(stream, back); err != nil {
		t.Fatalf("the old channel's stream stopped answering: %v", err)
	}

	if err := old.session.Err(); err != nil {
		t.Fatalf("the old channel closed under an open stream: %v", err)
	}

	_ = stream.Close()

	select {
	case <-old.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the old channel outlived its last stream")
	}
}

// ONE DRAINING CHANNEL PER NODE: a node dialling again and again holds no more than two
// connections, so a third closes the oldest, live stream or not.
func TestAThirdChannelClosesTheOldestDrainingOne(t *testing.T) {
	t.Parallel()

	var b channelBook

	first, _ := dialled(t, "incarnation-1")
	b.install(interactive, first)

	stream, err := first.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	second, _ := dialled(t, "incarnation-1")
	b.install(interactive, second)

	third, _ := dialled(t, "incarnation-1")
	b.install(interactive, third)

	select {
	case <-first.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a third channel left the oldest open")
	}

	if err := second.session.Err(); err != nil {
		t.Errorf("the channel draining behind the newest was closed: %v", err)
	}
}

// A STOPPING PLANE CLOSES EVERY CHANNEL, the draining ones too, and refuses one dialled
// after: a connection hijacked while it stopped would otherwise outlive it.
func TestAStoppingPlaneClosesEveryChannelAndTakesNoMore(t *testing.T) {
	t.Parallel()

	var b channelBook

	draining, _ := dialled(t, "incarnation-1")
	b.install(interactive, draining)

	stream, err := draining.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	current, _ := dialled(t, "incarnation-1")
	b.install(interactive, current)

	b.closeAll()

	for name, c := range map[string]*channel{"the current channel": current, "the draining channel": draining} {
		select {
		case <-c.session.Done():
		case <-time.After(10 * time.Second):
			t.Errorf("%s outlived the plane's stop", name)
		}
	}

	late, _ := dialled(t, "incarnation-1")
	if b.install(interactive, late) {
		t.Error("a channel dialled after the plane stopped was taken")
	}
}

// A CHANNEL THAT ENDS IS FORGOTTEN, so an open waits for the next one rather than failing
// on a closed session.
func TestAnEndedChannelIsForgotten(t *testing.T) {
	t.Parallel()

	var b channelBook

	c, n := dialled(t, "incarnation-1")
	b.install(interactive, c)

	_ = n.session.Close()

	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()

		return b.channels[interactive] == nil
	})
}

// A NODE'S REFUSAL IS ANSWERED BY ITS SENTINEL AND NOTHING THE NODE WROTE, and a code this
// plane does not know is could-not-tell rather than any particular no.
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
		err := refusedBy("n1", &mux.Refusal{Code: code, Reason: "/srv/jail/secret"})
		if !errors.Is(err, want) {
			t.Errorf("%s answered %v, want %v", code, err, want)
		}

		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s quoted the node's reason: %v", code, err)
		}

		for other, sentinel := range refusalSentinels {
			if !errors.Is(sentinel, want) && errors.Is(err, sentinel) {
				t.Errorf("%s answered %v, which is also %s's", code, err, other)
			}
		}
	}
}

// A CHANNEL'S CERTIFICATE IS ASKED ABOUT AT EVERY OPEN: one revoked since the channel was
// dialled closes it and opens nothing, and a revocation list that cannot be read opens
// nothing as could-not-tell, leaving the channel for the next open.
func TestAChannelsCertificateIsAskedAboutAtEveryOpen(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), "deployment", time.Minute)
	p.nodes["n1"] = &node{name: "n1", incarnation: "incarnation-1", wireVersion: nodeapi.VersionRelayChannel}

	c, _ := dialled(t, "incarnation-1")

	var (
		mu     sync.Mutex
		answer error
	)

	setAnswer := func(err error) {
		mu.Lock()
		answer = err
		mu.Unlock()
	}

	c.admit = func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()

		return answer
	}
	p.channels.install(interactive, c)

	open := nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal, Lease: "lease-1"}

	stream, err := p.OpenNodeStream(t.Context(), "n1", open)
	if err != nil {
		t.Fatalf("an open on an admitted channel: %v", err)
	}

	_ = stream.Close()

	setAnswer(errors.New("the ledger did not answer"))

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrStreamUnavailable) {
		t.Fatalf("an open whose certificate could not be checked answered %v", err)
	}

	if err := c.session.Err(); err != nil {
		t.Fatalf("could-not-tell closed the channel: %v", err)
	}

	setAnswer(ErrChannelRevoked)

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelRevoked) {
		t.Fatalf("an open on a revoked channel answered %v", err)
	}

	select {
	case <-c.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a revoked channel was left open")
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
