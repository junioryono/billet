package nodeplane

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/wirecert"
)

// nodeSide is a node's end of a relay channel: it accepts every stream with an echo, and
// counts the opens it was asked.
type nodeSide struct {
	session *mux.Session
	opens   atomic.Int64
}

func dialled(t *testing.T, incarnation string) (*channel, *nodeSide) {
	t.Helper()

	a, b := net.Pipe()
	n := &nodeSide{}
	n.session = mux.Accept(t.Context(), b, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		n.opens.Add(1)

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

	return &channel{incarnation: incarnation, session: plane, admit: func(context.Context) error { return nil },
		dial: dials.Add(1)}, n
}

// dials numbers the test channels' dials as a node process numbers its own, always newer.
var dials atomic.Uint64

var interactive = channelKey{node: "n1", class: "interactive"}

// registeredAs is a node whose registered process the test sets, at the channel's wire.
type registeredAs struct {
	mu          sync.Mutex
	incarnation string
}

// supersede registers a successor, incarnation-2, in place of whatever was registered.
func (r *registeredAs) supersede() {
	r.mu.Lock()
	r.incarnation = "incarnation-2"
	r.mu.Unlock()
}

func (r *registeredAs) get() (string, int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.incarnation, nodeapi.VersionRelayChannel, r.incarnation != ""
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

func roundTrips(t *testing.T, stream io.ReadWriter, msg string) {
	t.Helper()

	if _, err := stream.Write([]byte(msg)); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}

	back := make([]byte, len(msg))
	if _, err := io.ReadFull(stream, back); err != nil || string(back) != msg {
		t.Fatalf("read back %q, %v; want %q", back, err, msg)
	}
}

// A CHANNEL IS ANSWERED ONLY FOR THE PROCESS REGISTERED NOW: a superseded process reaches
// only what it held, and a stream is not one, so its channel is closed when found.
func TestAChannelIsOnlyThePlaneOfItsOwnProcess(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	old, _ := dialled(t, "incarnation-1")
	if !b.install(t.Context(), interactive, old, reg.get) {
		t.Fatal("the registered process's channel was not taken")
	}

	reg.supersede()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, err := b.current(ctx, interactive, reg.get); err == nil {
		t.Fatal("a superseded process's channel was answered")
	}

	select {
	case <-old.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a superseded process's channel was left open")
	}

	fresh, _ := dialled(t, "incarnation-2")
	b.install(t.Context(), interactive, fresh, reg.get)

	got, err := b.current(t.Context(), interactive, reg.get)
	if err != nil || got != fresh {
		t.Fatalf("the registered process's channel answered %v, %v", got, err)
	}
}

// A DIAL VALIDATED BEFORE A SUCCESSOR REGISTERED NEVER DISPLACES THE SUCCESSOR'S CHANNEL:
// installing is judged again against the process registered now.
func TestALateDialNeverDisplacesTheSuccessor(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-2"}

	successor, _ := dialled(t, "incarnation-2")
	b.install(t.Context(), interactive, successor, reg.get)

	late, _ := dialled(t, "incarnation-1")
	if b.install(t.Context(), interactive, late, reg.get) {
		t.Fatal("a superseded process's dial was taken in place of the successor's")
	}

	if got, err := b.current(t.Context(), interactive, reg.get); err != nil || got != successor {
		t.Fatalf("after a late dial the book answered %v, %v; want the successor's channel", got, err)
	}

	if successor.session.Err() != nil {
		t.Error("a late dial closed the successor's channel")
	}
}

// AN OPEN THAT BEGAN BEFORE THE NODE REGISTERED AGAIN NEVER CLOSES THE NEW PROCESS'S
// CHANNEL: it reads which process is registered on every pass, under the book's lock, so it
// finds the successor's channel as the one to open on, not as a stale one to close.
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
	reg.supersede()

	successor, _ := dialled(t, "incarnation-2")
	b.install(t.Context(), interactive, successor, reg.get)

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
	b.install(t.Context(), interactive, c, reg.get)

	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(channelWait / 2):
		t.Fatal("the open waited past the channel's arrival")
	}
}

// A STOPPING PLANE WAKES EVERY OPEN WAITING FOR A CHANNEL, which hears that it is stopping
// rather than waiting out its bound for a channel the book will never take.
func TestAStoppingPlaneWakesTheOpensWaiting(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}
	answered := make(chan error, 1)

	go func() {
		_, err := b.current(t.Context(), interactive, reg.get)
		answered <- err
	}()

	parked(t, &b)
	b.closeAll()

	select {
	case err := <-answered:
		if !errors.Is(err, errStopping) {
			t.Fatalf("an open waiting through a stop answered %v", err)
		}
	case <-time.After(channelWait / 2):
		t.Fatal("an open waiting through a stop waited on")
	}
}

// A CHANNEL DIALLED AGAIN REPLACES THE OLD ONE, AND THE OLD ONE IS CLOSED with every stream
// on it, which ends with the channel's loss: a node dials again only once its channel has
// ended, so the channel replaced is one the node already let go, and a stream on it reaches
// nothing.
func TestAReplacedChannelIsClosedWithItsStreams(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	old, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, old, registeredOne)

	stream, err := old.session.Open(t.Context(), []byte("a terminal"))
	if err != nil {
		t.Fatal(err)
	}

	roundTrips(t, stream, "the stream answers before the redial")

	fresh, _ := dialled(t, "incarnation-1")
	if !b.install(t.Context(), interactive, fresh, registeredOne) {
		t.Fatal("the redial was not taken")
	}

	// INSTALL RETURNS ONCE THE OLD CHANNEL IS CLOSED, not merely asked to close.
	select {
	case <-old.session.Done():
	default:
		t.Fatal("install returned before the replaced channel had closed")
	}

	if err := old.session.Err(); !errors.Is(err, mux.ErrClosed) {
		t.Fatalf("the replaced channel answers %v once the redial is taken, want mux.ErrClosed", err)
	}

	if _, err := io.ReadAll(stream); !errors.Is(err, mux.ErrClosed) {
		t.Fatalf("a stream on the replaced channel ended with %v, want mux.ErrClosed", err)
	}

	if got, err := b.current(t.Context(), interactive, reg.get); err != nil || got != fresh {
		t.Fatalf("a new open went to %v, %v; want the new channel", got, err)
	}

	stopsBounded(t, &b)
}

// stopsBounded stops b and fails if the stop never returns: a channel counted closing and
// never marked closed would hold it for ever.
func stopsBounded(t *testing.T, b *channelBook) {
	t.Helper()

	stopped := make(chan struct{})

	go func() {
		b.closeAll()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the plane's stop never returned")
	}
}

// A STOPPING PLANE CLOSES EVERY CHANNEL and refuses one dialled after: a connection hijacked
// while it stopped would otherwise outlive it.
func TestAStoppingPlaneClosesEveryChannelAndTakesNoMore(t *testing.T) {
	t.Parallel()

	var b channelBook

	first, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, first, registeredOne)

	other, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), channelKey{node: "n2", class: nodeapi.ChannelInteractive}, other, registeredOne)

	b.closeAll()

	for name, c := range map[string]*channel{"n1's channel": first, "n2's channel": other} {
		if err := c.session.Err(); !errors.Is(err, mux.ErrClosed) {
			t.Errorf("%s answers %v once the plane stopped, want mux.ErrClosed", name, err)
		}
	}

	late, _ := dialled(t, "incarnation-1")
	if b.install(t.Context(), interactive, late, registeredOne) {
		t.Error("a channel dialled after the plane stopped was taken")
	}
}

// A NODE BELOW THE CHANNEL'S WIRE HAS NONE: its dial is not taken, an open is told its wire
// is too old rather than waiting, and the route refuses it before it is hijacked.
func TestANodeBelowTheChannelsWireHasNone(t *testing.T) {
	t.Parallel()

	older := func() (string, int, bool) { return "incarnation-1", nodeapi.VersionRelayChannel - 1, true }

	var b channelBook

	c, _ := dialled(t, "incarnation-1")
	if b.install(t.Context(), interactive, c, older) {
		t.Error("a channel from a node below the channel's wire was taken")
	}

	if _, err := b.current(t.Context(), interactive, older); !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("an open on a node below the channel's wire answered %v, want ErrChannelTooOld", err)
	}

	p := aPlaneWithNode()

	p.mu.Lock()
	p.nodes["n1"].wireVersion = nodeapi.VersionRelayChannel - 1
	p.publishRegistration(p.nodes["n1"])
	p.mu.Unlock()

	h := &handler{plane: p}
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", nil)
	req.SetPathValue("node", "n1")
	req.SetPathValue("class", string(nodeapi.ChannelInteractive))
	req.Header.Set("Upgrade", nodeapi.ChannelProtocol)
	req.Header.Set(nodeapi.HeaderIncarnation, "incarnation-1")

	h.channel(rec, req)

	if rec.Code != http.StatusConflict {
		t.Errorf("a dial from a node below the channel's wire answered %d, want %d", rec.Code, http.StatusConflict)
	}
}

// A CHANNEL THAT ENDS IS FORGOTTEN, so an open waits for the next one rather than failing
// on a closed session.
func TestAnEndedChannelIsForgotten(t *testing.T) {
	t.Parallel()

	var b channelBook

	c, n := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, c, registeredOne)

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

// registeredOne is a node registered as incarnation-1 at the channel's wire.
func registeredOne() (string, int, bool) { return "incarnation-1", nodeapi.VersionRelayChannel, true }

// aPlaneWithNode is a plane with n1 registered as incarnation-1 at the channel's wire.
func aPlaneWithNode() *Plane {
	p := New(slog.New(slog.DiscardHandler), "deployment", time.Minute)
	p.nodes["n1"] = &node{name: "n1", incarnation: "incarnation-1", wireVersion: nodeapi.VersionRelayChannel}
	p.publishRegistration(p.nodes["n1"])

	return p
}

// A WORKSPACE'S STREAM GOES ONLY TO A PROCESS THAT PROVES ITS FORKS (VersionRestoreBarrier):
// one below it is refused before a channel is chosen, and so is one whose registration
// fell below it while its channel was admitted; a job's terminal is unchanged.
func TestAWorkspacesStreamGoesOnlyToAProcessThatProvesItsForks(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamWorkspaceTerminal, nodeapi.StreamWorkspacePort} {
		p := aPlaneWithNode()
		p.nodes["n1"].wireVersion = nodeapi.VersionRestoreBarrier - 1
		p.publishRegistration(p.nodes["n1"])

		c, _ := dialled(t, "incarnation-1")
		p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

		open := nodeapi.StreamOpen{Kind: kind, Compute: "compute-1", Port: 3000}
		if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
			t.Errorf("a %s to a process below the restore barrier answered %v, want ErrChannelTooOld", kind, err)
		}

		stream, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal,
			Lease: "lease-1"})
		if err != nil {
			t.Fatalf("a job's terminal on the same process: %v", err)
		}

		_ = stream.Close()

		// AT THE BARRIER WHEN ASKED, BELOW IT ONCE ITS CHANNEL WAS ADMITTED.
		p = aPlaneWithNode()
		p.nodes["n1"].wireVersion = nodeapi.VersionRestoreBarrier
		p.publishRegistration(p.nodes["n1"])

		c, _ = dialled(t, "incarnation-1")
		c.admit = func(context.Context) error {
			p.mu.Lock()
			p.nodes["n1"].wireVersion = nodeapi.VersionRestoreBarrier - 1
			p.mu.Unlock()
			p.publishRegistration(p.nodes["n1"])

			return nil
		}
		p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

		if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
			t.Errorf("a %s to a process that fell below the restore barrier answered %v, want ErrChannelTooOld",
				kind, err)
		}
	}
}

// A WORKSPACE'S CHECKOUT IS READ ONLY FROM A PROCESS THAT READS ONE (VersionWorkspaceCheckout,
// #1039): one below it, at the restore barrier and the browser sessions' wire, is refused
// before anything is opened; one at it is opened.
func TestACheckoutStreamGoesOnlyToAProcessThatReadsOne(t *testing.T) {
	t.Parallel()

	open := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceCheckout, Compute: "compute-1"}

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionWorkspaceCheckout - 1
	p.publishRegistration(p.nodes["n1"])

	c, _ := dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("a checkout's stream to a process below its wire answered %v, want ErrChannelTooOld", err)
	}

	p = aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionWorkspaceCheckout
	p.publishRegistration(p.nodes["n1"])

	c, _ = dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	stream, err := p.OpenNodeStream(t.Context(), "n1", open)
	if err != nil {
		t.Fatalf("a checkout's stream to a process at its wire: %v", err)
	}

	_ = stream.Close()

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceCheckout); got != nodeapi.ChannelInteractive {
		t.Errorf("a checkout's stream is opened on the %s channel, want interactive", got)
	}
}

// A WORKSPACE'S AGENT'S STATE IS ASKED ONLY OF A PROCESS THAT ASKS IT (VersionAgentState,
// #1324): one below it, which reads a checkout, is refused before anything is opened, so the
// plane says the node is too old rather than that no agent runs; one at it is opened, on the
// interactive channel.
func TestAnAgentStateStreamGoesOnlyToAProcessThatAsksIt(t *testing.T) {
	t.Parallel()

	open := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgent, Compute: "compute-1"}

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionAgentState - 1
	p.publishRegistration(p.nodes["n1"])

	c, node := dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("an agent's state stream to a process below its wire answered %v, want ErrChannelTooOld", err)
	}

	if n := node.opens.Load(); n != 0 {
		t.Errorf("a process below the wire was sent %d opens, want none", n)
	}

	p = aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionAgentState
	p.publishRegistration(p.nodes["n1"])

	c, _ = dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	stream, err := p.OpenNodeStream(t.Context(), "n1", open)
	if err != nil {
		t.Fatalf("an agent's state stream to a process at its wire: %v", err)
	}

	_ = stream.Close()

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceAgent); got != nodeapi.ChannelInteractive {
		t.Errorf("an agent's state stream is opened on the %s channel, want interactive", got)
	}
}

// AN OWNER'S START OF A WORKSPACE'S AGENT IS ASKED ONLY OF A PROCESS THAT ASKS IT (VersionAgentStart,
// #1462), either kind: one below it, which reads the agent's state, is refused before anything is
// opened, so the plane says the node is too old; one at it is sent ONE open for one ask, since
// the open changes the guest, on the interactive channel.
func TestAnAgentStartStreamGoesOnlyToAProcessThatAsksIt(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamWorkspaceAgentStart, nodeapi.StreamWorkspaceAgentRestart} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()

			open := nodeapi.StreamOpen{Kind: kind, Compute: "compute-1"}

			p := aPlaneWithNode()
			p.nodes["n1"].wireVersion = nodeapi.VersionAgentStart - 1
			p.publishRegistration(p.nodes["n1"])

			c, node := dialled(t, "incarnation-1")
			p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

			if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
				t.Errorf("an agent's start to a process below its wire answered %v, want ErrChannelTooOld", err)
			}

			if n := node.opens.Load(); n != 0 {
				t.Errorf("a process below the wire was sent %d opens, want none", n)
			}

			p = aPlaneWithNode()
			p.nodes["n1"].wireVersion = nodeapi.VersionAgentStart
			p.publishRegistration(p.nodes["n1"])

			c, node = dialled(t, "incarnation-1")
			p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

			stream, err := p.OpenNodeStream(t.Context(), "n1", open)
			if err != nil {
				t.Fatalf("an agent's start to a process at its wire: %v", err)
			}

			_ = stream.Close()

			if n := node.opens.Load(); n != 1 {
				t.Errorf("one ask of an agent's start sent %d opens, want one", n)
			}

			if got := nodeapi.StreamClass(kind); got != nodeapi.ChannelInteractive {
				t.Errorf("an agent's start is opened on the %s channel, want interactive", got)
			}
		})
	}
}

// A CHANNEL'S CERTIFICATE IS ASKED ABOUT AT EVERY OPEN: one revoked since the channel was
// dialled closes it and opens nothing, and a revocation list that cannot be read opens
// nothing as could-not-tell, leaving the channel for the next open.
func TestAChannelsCertificateIsAskedAboutAtEveryOpen(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()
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
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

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

// AN OPEN NEVER REACHES A SUPERSEDED PROCESS BECAUSE ITS CERTIFICATE CHECK WAS SLOW, whatever
// the check answers: the node registers again while the old channel is being admitted, its
// new process dials a moment later, and the open goes to the new process's node. What was
// asked about the displaced channel is not the open's answer.
func TestAnAdmissionCrossingARegistrationChoosesAgain(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]error{
		"an admitted certificate":               nil,
		"a certificate revoked since":           ErrChannelRevoked,
		"a revocation list that cannot be read": errors.New("the ledger did not answer"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := aPlaneWithNode()

			old, oldNode := dialled(t, "incarnation-1")
			admitting := make(chan struct{})
			release := make(chan struct{})

			old.admit = func(context.Context) error {
				close(admitting)
				<-release

				return answer
			}

			p.channels.install(t.Context(), interactive, old, p.registrationOf("n1"))

			type result struct {
				stream io.ReadWriteCloser
				err    error
			}

			opened := make(chan result, 1)

			go func() {
				st, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal,
					Lease: "lease-1"})
				opened <- result{st, err}
			}()

			// THE REGISTRATION CHANGES FIRST, while the old channel is being admitted, and the
			// successor has not dialled yet: only the registration says the old one is stale.
			<-admitting

			p.mu.Lock()
			p.nodes["n1"].incarnation = "incarnation-2"
			p.publishRegistration(p.nodes["n1"])
			p.mu.Unlock()

			close(release)

			// THE OPEN CHOSE AGAIN before the successor dials: reading the registration anew,
			// it found the old channel a superseded process's and closed it, so it is the
			// registration, and nothing the successor did, that sent the open elsewhere.
			select {
			case <-old.session.Done():
			case got := <-opened:
				t.Fatalf("the open answered before the successor dialled: %v", got.err)
			case <-time.After(channelWait):
				t.Fatal("the open never chose its channel again after the node registered again")
			}

			successor, successorNode := dialled(t, "incarnation-2")
			if !p.channels.install(t.Context(), interactive, successor, p.registrationOf("n1")) {
				t.Fatal("the successor's channel was not taken")
			}

			got := <-opened
			if got.err != nil {
				t.Fatalf("the open across a registration answered %v", got.err)
			}

			_ = got.stream.Close()

			if n := oldNode.opens.Load(); n != 0 {
				t.Errorf("the superseded process was asked for %d streams", n)
			}

			if n := successorNode.opens.Load(); n != 1 {
				t.Errorf("the registered process was asked for %d streams, want 1", n)
			}
		})
	}
}

// recordedRevocations answers whether a certificate is revoked, and records what it was
// asked.
type recordedRevocations struct {
	Revocations

	mu      sync.Mutex
	asked   []string
	revoked bool
	err     error
}

func (r *recordedRevocations) CertRevokedFor(_ context.Context, node, serial string, issuedAt time.Time) (bool,
	error,
) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, node+" "+serial+" "+issuedAt.UTC().Format(time.RFC3339))

	return r.revoked, r.err
}

// THE CHANNEL'S ADMISSION ASKS THE REVOCATION LIST ABOUT THE CERTIFICATE THAT DIALLED IT:
// its node, its serial and the moment it was minted (NotBefore plus the skew certificates are
// dated back by), at every asking, and answers by what the list says now.
func TestAChannelsAdmissionAsksAboutItsOwnCertificate(t *testing.T) {
	t.Parallel()

	notBefore := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(0x5e1f), NotBefore: notBefore,
		NotAfter: time.Now().Add(24 * time.Hour)}

	revocations := &recordedRevocations{}
	h := &handler{requireCert: true, revocations: revocations}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", http.NoBody)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}

	admit := h.channelAdmission(r, "n1")

	if err := admit(t.Context()); err != nil {
		t.Fatalf("a certificate nobody revoked: %v", err)
	}

	want := "n1 " + wirecert.Serial(leaf) + " " + notBefore.Add(wirecert.ClockSkew).Format(time.RFC3339)
	if len(revocations.asked) != 1 || revocations.asked[0] != want {
		t.Fatalf("the list was asked %v, want %q", revocations.asked, want)
	}

	revocations.mu.Lock()
	revocations.revoked = true
	revocations.mu.Unlock()

	if err := admit(t.Context()); !errors.Is(err, ErrChannelRevoked) {
		t.Fatalf("a certificate revoked since the dial answered %v", err)
	}

	revocations.mu.Lock()
	revocations.revoked, revocations.err = false, errors.New("the ledger did not answer")
	revocations.mu.Unlock()

	if err := admit(t.Context()); err == nil || errors.Is(err, ErrChannelRevoked) {
		t.Fatalf("a list that could not be read answered %v, want could-not-tell", err)
	}

	if len(revocations.asked) != 3 {
		t.Errorf("the list was asked %d times over three admissions", len(revocations.asked))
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

// A REVOCATION REACHES A CHANNEL NOBODY OPENS ON: its certificate is asked about every
// readmitEvery, one proved revoked is closed with the terminal it carries, and one the
// list could not answer for is kept, as it is at an open.
func TestARevocationReachesAChannelNobodyOpensOn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			b       channelBook
			mu      sync.Mutex
			answer  error
			askings int
		)

		c, _ := dialled(t, "incarnation-1")
		c.admit = func(ctx context.Context) error {
			mu.Lock()
			defer mu.Unlock()

			askings++

			// THE ASKING'S CONTEXT IS LIVE AND BOUNDED BY readmitEvery, as a ledger read
			// under it needs: an ended one would make every asking could-not-tell.
			if err := ctx.Err(); err != nil {
				t.Errorf("the certificate was asked about under an ended context: %v", err)
			}

			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != readmitEvery {
				t.Errorf("the asking's deadline is %v away (set %t), want %v", time.Until(deadline), ok, readmitEvery)
			}

			return answer
		}

		b.install(t.Context(), interactive, c, registeredOne)

		held, err := c.session.Open(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}

		// COULD-NOT-TELL, at the first asking: the channel and its terminal stay.
		mu.Lock()
		answer = errors.New("the ledger did not answer")
		mu.Unlock()

		time.Sleep(readmitEvery + time.Second)
		synctest.Wait()

		if err := c.session.Err(); err != nil {
			t.Fatalf("a revocation list that could not answer closed the channel: %v", err)
		}

		mu.Lock()
		answer = ErrChannelRevoked
		mu.Unlock()

		time.Sleep(readmitEvery)
		synctest.Wait()

		if err := c.session.Err(); !errors.Is(err, mux.ErrClosed) {
			t.Fatalf("a channel whose certificate was revoked answers %v, want mux.ErrClosed", err)
		}

		if _, err := io.ReadAll(held); !errors.Is(err, mux.ErrClosed) {
			t.Fatalf("the terminal on a revoked channel ended with %v, want mux.ErrClosed", err)
		}

		mu.Lock()
		defer mu.Unlock()

		if askings != 2 {
			t.Errorf("the certificate was asked about %d times in two periods, want 2", askings)
		}
	})
}

// A SUCCESSOR'S REGISTRATION CLOSES THE SUPERSEDED PROCESS'S CHANNEL, with the stream on it,
// at once: nothing waits for an open to find it.
func TestARegistrationClosesTheSupersededProcesssChannel(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	old, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, old, reg.get)

	held, err := old.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	other, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), channelKey{node: "n2", class: nodeapi.ChannelInteractive}, other, registeredOne)

	reg.supersede()
	b.dropSuperseded("n1", reg.get)

	if err := old.session.Err(); !errors.Is(err, mux.ErrClosed) {
		t.Fatalf("the superseded process's channel answers %v after its successor registered, want mux.ErrClosed", err)
	}

	if _, err := io.ReadAll(held); !errors.Is(err, mux.ErrClosed) {
		t.Fatalf("the stream on the superseded channel ended with %v, want mux.ErrClosed", err)
	}

	if err := other.session.Err(); err != nil {
		t.Fatalf("another node's channel was closed by n1's registration: %v", err)
	}

	stopsBounded(t, &b)
}

// REGISTERING AGAIN IS WHAT CLOSES IT: the plane's own registration drops the superseded
// process's channel, so the rule holds for the path every node takes.
func TestASuccessorsRegistrationIsWhatClosesTheOldChannel(t *testing.T) {
	t.Parallel()

	p := archPlane(t, archNode("incarnation-1", config.ArchX64))

	old, _ := dialled(t, "incarnation-1")
	if !p.channels.install(t.Context(), interactive, old, p.registrationOf("n1")) {
		t.Fatal("the registered process's channel was not taken")
	}

	if _, err := p.Register(t.Context(), archNode("incarnation-2", config.ArchX64)); err != nil {
		t.Fatalf("register the successor: %v", err)
	}

	if err := old.session.Err(); !errors.Is(err, mux.ErrClosed) {
		t.Fatalf("the superseded process's channel answers %v once its successor registered, want mux.ErrClosed", err)
	}
}

// A NODE THAT ENDS A STREAM BEFORE ANSWERING IT IS COULD-NOT-TELL: neither a refusal nor a
// lost channel, so the open answers ErrStreamUnavailable and the channel stays.
func TestAStreamTheNodeResetBeforeAnsweringIsUnavailable(t *testing.T) {
	t.Parallel()

	for name, code := range map[string]byte{"lost": mux.ResetLost, "normal": mux.ResetNormal} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			resetBeforeAnswering(t, code)
		})
	}
}

// resetBeforeAnswering opens a stream on a node that resets it with code before answering.
func resetBeforeAnswering(t *testing.T, code byte) {
	t.Helper()

	p := aPlaneWithNode()

	planeEnd, nodeEnd := net.Pipe()
	session := mux.Open(t.Context(), planeEnd, mux.Options{})

	t.Cleanup(func() {
		_ = session.Close()
		_ = nodeEnd.Close()
	})

	// THE NODE, BY HAND: it reads the open's header and payload and resets the stream.
	go func() {
		head := make([]byte, 9)
		if _, err := io.ReadFull(nodeEnd, head); err != nil {
			return
		}

		if _, err := io.CopyN(io.Discard, nodeEnd, int64(binary.BigEndian.Uint32(head[5:]))); err != nil {
			return
		}

		reset := []byte{7, head[1], head[2], head[3], head[4], 0, 0, 0, 1, code}
		if _, err := nodeEnd.Write(reset); err != nil {
			return
		}

		_, _ = io.Copy(io.Discard, nodeEnd) //nolint:errcheck // the node reads on so the plane's writes never block
	}()

	c := &channel{incarnation: "incarnation-1", session: session, admit: func(context.Context) error { return nil },
		dial: dials.Add(1)}
	if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
		t.Fatal("the channel was not taken")
	}

	_, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal, Lease: "lease-1"})
	if !errors.Is(err, ErrStreamUnavailable) || errors.Is(err, ErrNoChannel) {
		t.Fatalf("a stream the node reset before answering answered %v, want ErrStreamUnavailable alone", err)
	}

	if err := session.Err(); err != nil {
		t.Fatalf("a stream's reset ended its channel: %v", err)
	}
}

// A DIAL THE NODE GAVE UP ON NEVER REPLACES ITS RETRY, however late it arrives: the node
// numbers its dials, and the plane takes none no newer than one it has taken, so a dial
// stalled on the way, even one the plane first hears of after the retry, cannot close the
// retry's channel and the terminal on it. A successor's first dial is taken whatever its
// predecessor's numbers were.
func TestADialTheNodeGaveUpOnNeverReplacesItsRetry(t *testing.T) {
	t.Parallel()

	p := archPlane(t, archNode("incarnation-1", config.ArchX64))

	retry, _ := dialled(t, "incarnation-1")
	retry.dial = 2

	if !p.channels.install(t.Context(), interactive, retry, p.registrationOf("n1")) {
		t.Fatal("the retry was not taken")
	}

	held, err := retry.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	// THE DIAL GIVEN UP ON ARRIVES NOW, after the retry.
	stalled, _ := dialled(t, "incarnation-1")
	stalled.dial = 1

	if p.channels.install(t.Context(), interactive, stalled, p.registrationOf("n1")) {
		t.Fatal("a dial the node had given up on replaced its retry")
	}

	roundTrips(t, held, "the retry's terminal still answers")

	// NOR ONCE THE RETRY HAS ENDED: the stalled dial is no newer for it.
	_ = retry.session.Close()

	waitUntil(t, func() bool {
		p.channels.mu.Lock()
		defer p.channels.mu.Unlock()

		return p.channels.channels[interactive] == nil
	})

	if p.channels.install(t.Context(), interactive, stalled, p.registrationOf("n1")) {
		t.Error("a dial older than an ended channel was taken")
	}

	// A SUCCESSOR NUMBERS FROM ONE AGAIN, and its first dial is taken.
	if _, err := p.Register(t.Context(), archNode("incarnation-2", config.ArchX64)); err != nil {
		t.Fatalf("register the successor: %v", err)
	}

	first, _ := dialled(t, "incarnation-2")
	first.dial = 1

	if !p.channels.install(t.Context(), interactive, first, p.registrationOf("n1")) {
		t.Error("a successor's first dial was refused for its predecessor's numbers")
	}
}

// A DIAL CARRYING NO NUMBER IS REFUSED before its connection is taken: the plane could not
// tell it from one the node gave up on.
func TestADialWithoutItsNumberIsRefused(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()
	h := &handler{plane: p}

	for name, number := range map[string]string{"none": "", "zero": "0", "not a number": "x"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", nil)
		req.SetPathValue("node", "n1")
		req.SetPathValue("class", string(nodeapi.ChannelInteractive))
		req.Header.Set("Upgrade", nodeapi.ChannelProtocol)
		req.Header.Set(nodeapi.HeaderIncarnation, "incarnation-1")

		if number != "" {
			req.Header.Set(nodeapi.HeaderChannelDial, number)
		}

		h.channel(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: a dial without its number answered %d, want %d", name, rec.Code, http.StatusBadRequest)
		}
	}
}

// slowClose is a connection whose Close waits for release.
type slowClose struct {
	net.Conn

	release chan struct{}
}

func (c slowClose) Close() error {
	<-c.release

	return c.Conn.Close()
}

// A SECOND STOP WAITS FOR THE FIRST'S CLOSES: a plane told to stop twice returns from
// neither while a channel the first took out of the book is still closing.
func TestASecondStopWaitsForTheFirstsCloses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b channelBook

		a, n := net.Pipe()
		release := make(chan struct{})
		session := mux.Open(t.Context(), slowClose{Conn: a, release: release}, mux.Options{})
		node := mux.Accept(t.Context(), n, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
			return nil, &mux.Refusal{Code: nodeapi.StreamNotFound}
		})

		c := &channel{incarnation: "incarnation-1", session: session, admit: func(context.Context) error { return nil },
			dial: dials.Add(1)}
		b.install(t.Context(), interactive, c, registeredOne)

		first := make(chan struct{})

		go func() {
			b.closeAll()
			close(first)
		}()

		synctest.Wait()

		second := make(chan struct{})

		go func() {
			b.closeAll()
			close(second)
		}()

		synctest.Wait()

		select {
		case <-second:
			t.Fatal("a second stop returned while the first's channel was still closing")
		default:
		}

		// THE CLOSE ITSELF IS COUNTED, apart from the channel's watcher, which a held close
		// also keeps alive.
		counted := make(chan struct{})

		go func() {
			b.closing.Wait()
			close(counted)
		}()

		synctest.Wait()

		select {
		case <-counted:
			t.Fatal("a channel being closed by a stop was not counted closing")
		default:
		}

		close(release)
		synctest.Wait()

		for name, done := range map[string]chan struct{}{"the first stop": first, "the second stop": second} {
			select {
			case <-done:
			default:
				t.Errorf("%s never returned once the channel closed", name)
			}
		}

		_ = node.Close()
	})
}

// AN ASKING IN PROGRESS ENDS WITH ITS CHANNEL, and a stopped plane waits for it: a stop
// never returns with a watcher still asking the ledger about a channel it closed. The
// asking lingers after it is told to end, as a read finishing would, and the stop waits
// out the linger.
func TestAStoppedPlaneLeavesNoAskingBehind(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b channelBook

		asking := make(chan struct{})
		toldToEnd := make(chan error, 1)
		finish := make(chan struct{})

		c, _ := dialled(t, "incarnation-1")
		c.admit = func(ctx context.Context) error {
			close(asking)
			<-ctx.Done()
			toldToEnd <- ctx.Err()
			<-finish

			return errors.New("the asking was given up")
		}

		b.install(t.Context(), interactive, c, registeredOne)

		time.Sleep(readmitEvery + time.Second)
		<-asking

		stopped := make(chan struct{})

		go func() {
			b.closeAll()
			close(stopped)
		}()

		synctest.Wait()

		select {
		case err := <-toldToEnd:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the asking was told to end by %v, want context.Canceled from its channel's close", err)
			}
		default:
			t.Fatal("the channel's close did not tell the asking in progress to end")
		}

		select {
		case <-stopped:
			t.Fatal("a stop returned with the asking still in progress")
		default:
		}

		close(finish)
		synctest.Wait()

		select {
		case <-stopped:
		default:
			t.Fatal("the stop never returned once the asking ended")
		}
	})
}

// AN OPEN WAITING FOR A CHANNEL HEARS AT ONCE THAT IT WILL GET NONE: a successor registers
// below the channel's wire, and the open waiting for the old process's channel reads the
// registration again and answers that the wire is too old, rather than waiting out its
// bound.
func TestAnOpenWaitingHearsOfASuccessorBelowTheChannel(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			b       channelBook
			mu      sync.Mutex
			version = nodeapi.VersionRelayChannel
		)

		registered := func() (string, int, bool) {
			mu.Lock()
			defer mu.Unlock()

			return "incarnation-1", version, true
		}

		answered := make(chan error, 1)

		go func() {
			_, err := b.current(t.Context(), interactive, registered)
			answered <- err
		}()

		synctest.Wait()

		mu.Lock()
		version = nodeapi.VersionRelayChannel - 1
		mu.Unlock()

		b.dropSuperseded("n1", registered)
		synctest.Wait()

		select {
		case err := <-answered:
			if !errors.Is(err, ErrChannelTooOld) {
				t.Fatalf("the waiting open answered %v, want ErrChannelTooOld", err)
			}
		default:
			t.Fatal("the waiting open did not hear of the successor's registration")
		}
	})
}

// AN OPEN'S CERTIFICATE CHECK ENDS WITH ITS CHANNEL, and a stop waits for it: the open's
// own context still stands, so only the channel's close can end the check, and the stop
// returns only once the check has.
func TestAnOpensCertificateCheckEndsWithItsChannel(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := aPlaneWithNode()

		asking := make(chan struct{})
		toldToEnd := make(chan error, 1)
		finish := make(chan struct{})

		var once sync.Once

		release := func() { once.Do(func() { close(finish) }) }

		// RELEASED HOWEVER THE TEST ENDS, so a failed assertion never strands the check.
		t.Cleanup(release)

		c, _ := dialled(t, "incarnation-1")
		c.admit = func(ctx context.Context) error {
			// THE OPEN'S CHECK, by the mark on its context, never the periodic one.
			if ctx.Value(openMark{}) == nil {
				return nil
			}

			close(asking)
			<-ctx.Done()
			toldToEnd <- ctx.Err()
			<-finish

			return errors.New("the asking was given up")
		}

		if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
			t.Fatal("the channel was not taken")
		}

		opened := make(chan error, 1)

		go func() {
			_, err := p.OpenNodeStream(context.WithValue(t.Context(), openMark{}, true), "n1",
				nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal, Lease: "lease-1"})
			opened <- err
		}()

		<-asking

		stopped := make(chan struct{})

		go func() {
			p.CloseChannels()
			close(stopped)
		}()

		synctest.Wait()

		select {
		case err := <-toldToEnd:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the open's check was told to end by %v, want context.Canceled from its channel's close", err)
			}
		default:
			t.Fatal("the channel's close did not end the open's certificate check")
		}

		select {
		case <-stopped:
			t.Fatal("a stop returned with an open's certificate check still in progress")
		default:
		}

		release()
		synctest.Wait()

		select {
		case <-stopped:
		default:
			t.Fatal("the stop never returned once the check ended")
		}

		if err := <-opened; err == nil {
			t.Error("an open whose channel closed during its check was answered with a stream")
		}
	})
}

// A REGISTRATION RETURNS ONLY ONCE ITS PREDECESSOR'S CHANNEL HAS CLOSED, whoever is closing
// it: here an open found the stale channel first and began its close, which is held, and the
// successor's registration waits for it rather than finding the slot empty and returning.
func TestARegistrationWaitsForAPredecessorsCloseAlreadyBegun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b channelBook

		reg := &registeredAs{incarnation: "incarnation-1"}

		a, n := net.Pipe()
		gate := make(chan struct{})

		var once sync.Once

		release := func() { once.Do(func() { close(gate) }) }

		// RELEASED HOWEVER THE TEST ENDS, so a failed assertion never strands the closer.
		t.Cleanup(release)

		session := mux.Open(t.Context(), slowClose{Conn: a, release: gate}, mux.Options{})
		node := mux.Accept(t.Context(), n, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
			return nil, &mux.Refusal{Code: nodeapi.StreamNotFound}
		})

		old := &channel{incarnation: "incarnation-1", session: session, admit: func(context.Context) error { return nil },
			dial: dials.Add(1)}
		b.install(t.Context(), interactive, old, reg.get)

		// THE SUCCESSOR IS REGISTERED, and an open finds the stale channel before the
		// registration's own step runs: it begins the close, which is held.
		reg.supersede()

		looked := make(chan struct{})

		go func() {
			_, _ = b.current(t.Context(), interactive, reg.get) //nolint:errcheck // it waits out its bound; the close it began is what is checked
			close(looked)
		}()

		synctest.Wait()

		// THE OPEN BEGAN THE CLOSE, and the book says so: the slot is empty, and the old
		// channel is leaving under its key.
		b.mu.Lock()
		inSlot, leavingAs, leaving := b.channels[interactive], b.leaving[old], b.leaving[old] == interactive
		b.mu.Unlock()

		if inSlot != nil || !leaving {
			t.Fatalf("after the open found the stale channel the slot holds %v and it leaves as %v; want an "+
				"empty slot and it leaving as %v", inSlot, leavingAs, interactive)
		}

		registered := make(chan struct{})

		go func() {
			b.dropSuperseded("n1", reg.get)
			close(registered)
		}()

		synctest.Wait()

		select {
		case <-registered:
			t.Fatal("a registration returned while its predecessor's channel was still closing")
		default:
		}

		release()
		synctest.Wait()

		select {
		case <-registered:
		default:
			t.Fatal("the registration never returned once its predecessor's channel closed")
		}

		b.mu.Lock()
		_, still := b.leaving[old]
		b.mu.Unlock()

		if still {
			t.Error("a channel whose close returned is still counted leaving")
		}

		_ = node.Close()
		<-looked
	})
}

// A NODE WHOSE WIRE DROPPED BELOW THE CHANNEL'S HAS NO CHANNEL TAKEN AND KEEPS NONE: a dial
// is refused in the same step that takes its number, and a registration below the channel's
// wire, its incarnation the same, closes the channel it had.
func TestADropBelowTheChannelsWireEndsTheChannel(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()

	p.mu.Lock()
	p.nodes["n1"].wireVersion = nodeapi.VersionRelayChannel - 1
	p.publishRegistration(p.nodes["n1"])
	p.mu.Unlock()

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, dials.Add(1)) != nil {
		t.Error("a dial was claimed for a process whose wire is below the channel's")
	}

	var (
		b       channelBook
		mu      sync.Mutex
		version = nodeapi.VersionRelayChannel
	)

	registered := func() (string, int, bool) {
		mu.Lock()
		defer mu.Unlock()

		return "incarnation-1", version, true
	}

	c, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, c, registered)

	mu.Lock()
	version = nodeapi.VersionRelayChannel - 1
	mu.Unlock()

	b.dropSuperseded("n1", registered)

	if err := c.session.Err(); !errors.Is(err, mux.ErrClosed) {
		t.Errorf("a channel whose process's wire dropped below the channel's answers %v, want mux.ErrClosed", err)
	}
}

// hijackWriter is a response writer whose connection is hijacked onto conn, as the server's
// is, so the channel handler runs against its real owner.
type hijackWriter struct {
	header http.Header
	conn   net.Conn
	code   int
}

func (w *hijackWriter) Header() http.Header         { return w.header }
func (w *hijackWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *hijackWriter) WriteHeader(code int)        { w.code = code }

func (w *hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

// secondCloseWaits is a connection whose first Close closes it at once and whose later
// ones wait for release: the stop's cut goes through, and the handler's own close after it
// is held, so the handler's return can be watched for.
type secondCloseWaits struct {
	net.Conn

	closes  atomic.Int32
	release chan struct{}
}

func (c *secondCloseWaits) Close() error {
	// THE ORDINAL BEFORE THE CLOSE, so the close that wakes the handler is the first.
	held := c.closes.Add(1) > 1
	err := c.Conn.Close()

	if held {
		<-c.release
	}

	return err
}

// A STOP CUTS A CONNECTION THE HANDLER HAS HIJACKED AND NOT YET INSTALLED, and waits for the
// handler: its 101 is stuck on a peer that reads nothing, nothing else owns the connection,
// and a stop that returned would leave the socket and its permit held. Driven through the
// handler itself.
func TestAStopCutsAConnectionStillBeingUpgraded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := aPlaneWithNode()
		h := &handler{plane: p}

		near, far := net.Pipe()
		conn := &secondCloseWaits{Conn: near, release: make(chan struct{})}

		var once sync.Once

		release := func() { once.Do(func() { close(conn.release) }) }
		t.Cleanup(release)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", nil)
		req.SetPathValue("node", "n1")
		req.SetPathValue("class", string(nodeapi.ChannelInteractive))
		req.Header.Set("Upgrade", nodeapi.ChannelProtocol)
		req.Header.Set(nodeapi.HeaderIncarnation, "incarnation-1")
		req.Header.Set(nodeapi.HeaderChannelDial, "1")

		handled := make(chan struct{})

		go func() {
			h.channel(&hijackWriter{header: http.Header{}, conn: conn}, req)
			close(handled)
		}()

		// THE 101 IS STUCK: the peer reads nothing.
		synctest.Wait()

		cut := make(chan error, 1)

		go func() {
			_, err := far.Read(make([]byte, 1))
			cut <- err
		}()

		stopped := make(chan struct{})

		go func() {
			p.CloseChannels()
			close(stopped)
		}()

		synctest.Wait()

		select {
		case err := <-cut:
			// THE PEER READS WHAT WAS STUCK OR THE END; either way the connection moved,
			// and the next read must see it closed.
			if err == nil {
				_, err = far.Read(make([]byte, 256))
			}

			if err == nil {
				t.Error("the connection being upgraded still carried bytes after the stop")
			}
		default:
			t.Fatal("a stop left a connection being upgraded uncut")
		}

		select {
		case <-stopped:
			t.Fatal("a stop returned with the channel handler still running")
		default:
		}

		// THE HANDLER IS WHAT THE STOP WAITS FOR: its own close is the one held.
		select {
		case <-handled:
			t.Fatal("the handler returned before its own close was released")
		default:
		}

		release()
		synctest.Wait()

		for name, done := range map[string]chan struct{}{"the handler": handled, "the stop": stopped} {
			select {
			case <-done:
			default:
				t.Errorf("%s never returned once the handler's close was released", name)
			}
		}

		if p.channels.beginUpgrade() {
			t.Error("an upgrade began after the plane stopped")
		}
	})
}

// A STOPPED BOOK ANSWERS A DIAL WITHOUT ASKING WHO IS REGISTERED: asking takes the plane's
// mutex, which another node's registration may hold across a ledger write.
func TestAStoppedBookTakesNoDialAndAsksNothing(t *testing.T) {
	t.Parallel()

	var b channelBook

	b.closeAll()

	c, _ := dialled(t, "incarnation-1")
	asked := func() (string, int, bool) {
		t.Error("a stopped book asked who is registered")

		return "incarnation-1", nodeapi.VersionRelayChannel, true
	}

	if b.install(t.Context(), interactive, c, asked) {
		t.Error("a stopped book took a dial")
	}
}

// openMark marks an open's context, so a fake admission tells the open's check from the
// periodic one.
type openMark struct{}

// A DIAL THE BOOK REFUSES CARRIES NOTHING BUT ITS UPGRADE: the session starts only once the
// dial is taken, so one held while the book decides, across several keepalive ticks, and
// then refused, is closed having sent no frame.
func TestARefusedDialCarriesNothingButItsUpgrade(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := aPlaneWithNode()
		p.channels.opts = mux.Options{PingEvery: time.Second, DeadAfter: time.Hour}

		deciding := make(chan struct{})
		decide := make(chan struct{})

		var once sync.Once

		release := func() { once.Do(func() { close(decide) }) }
		t.Cleanup(release)

		p.channels.claim = func(string, string, nodeapi.ChannelClass, uint64) <-chan struct{} {
			close(deciding)
			<-decide

			return nil
		}

		near, far := net.Pipe()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", nil)
		req.SetPathValue("node", "n1")
		req.SetPathValue("class", string(nodeapi.ChannelInteractive))
		req.Header.Set("Upgrade", nodeapi.ChannelProtocol)
		req.Header.Set(nodeapi.HeaderIncarnation, "incarnation-1")
		req.Header.Set(nodeapi.HeaderChannelDial, "1")

		read := make(chan []byte, 1)

		go func() {
			all, _ := io.ReadAll(far) //nolint:errcheck // what was read before the close is what is checked
			read <- all
		}()

		handled := make(chan struct{})

		go func() {
			(&handler{plane: p}).channel(&hijackWriter{header: http.Header{}, conn: near}, req)
			close(handled)
		}()

		<-deciding

		// SEVERAL KEEPALIVE TICKS WHILE THE BOOK DECIDES.
		time.Sleep(3 * time.Second)
		synctest.Wait()

		release()
		<-handled

		got := string(<-read)
		want := "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + nodeapi.ChannelProtocol + "\r\n\r\n"

		if got != want {
			t.Fatalf("a refused dial carried %q, want its upgrade alone", got)
		}
	})
}

// A STOPPED BOOK ASKS NOTHING WHEN AN OPEN CHECKS ITS CHANNEL AGAIN, OR A REGISTRATION ARRIVES:
// asking takes the plane's mutex, and a stop needs the book's lock to finish.
func TestAStoppedBookAsksNothingOfALateOpenOrRegistration(t *testing.T) {
	t.Parallel()

	var b channelBook

	c, _ := dialled(t, "incarnation-1")
	b.install(t.Context(), interactive, c, registeredOne)
	b.closeAll()

	asked := func() (string, int, bool) {
		t.Error("a stopped book asked who is registered")

		return "incarnation-1", nodeapi.VersionRelayChannel, true
	}

	if b.stillCurrent(interactive, c, asked) {
		t.Error("a stopped book called a channel current")
	}

	b.dropSuperseded("n1", asked)
}

// THE CHANNEL BOOK NEVER WAITS FOR THE PLANE'S MUTEX, which a registration may hold across a
// ledger write: with it held, a channel is taken, an operator's attach to a job's terminal is
// opened over it and answers, and the plane's stop closes every channel and returns. The
// wire's shared fence, which a dial passes on its way to the book, still reads the plane's
// record (#1041).
func TestTheChannelBookNeverWaitsForThePlanesMutex(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()

	// A REGISTRATION'S LEDGER WRITE, holding the plane's mutex throughout.
	p.mu.Lock()
	defer p.mu.Unlock()

	done := make(chan error, 1)

	go func() {
		c, _ := dialled(t, "incarnation-1")
		if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
			done <- errors.New("the channel was not taken")

			return
		}

		stream, err := p.OpenGuestStream(t.Context(), "n1", "lease-1")
		if err == nil {
			_ = stream.Close()
			p.CloseChannels()
		}

		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("with the plane's mutex held: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a dial, an attach or a stop waited for the plane's mutex")
	}
}

// A CHANNEL ENDS WITH THE REGISTRATION IT WAS TAKEN UNDER: the node is forgotten (expired,
// or withdrawn) while its relay connection stays healthy, and the terminal on it ends, with
// no successor to close it.
func TestAChannelEndsWithItsRegistration(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()

	c, _ := dialled(t, "incarnation-1")
	if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
		t.Fatal("the channel was not taken")
	}

	held, err := c.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	roundTrips(t, held, "the terminal answers while the node is registered")

	p.mu.Lock()
	p.forgetNodeLocked(p.nodes["n1"])
	p.mu.Unlock()

	ended := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(held)
		ended <- err
	}()

	select {
	case err := <-ended:
		if !errors.Is(err, mux.ErrClosed) {
			t.Fatalf("the terminal ended with %v once its node was forgotten, want mux.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		_ = held.Close()

		t.Fatal("a terminal went on after the registration that took its channel ended")
	}
}

// A STOPPED PLANE'S REGISTRATION WAITS FOR ITS OWN NODE'S CHANNEL STILL CLOSING, and only
// for that: another node's registration returns at once.
func TestAStoppedPlanesRegistrationWaitsForItsOwnNodesClose(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b channelBook

		a, n := net.Pipe()
		gate := make(chan struct{})

		var once sync.Once

		release := func() { once.Do(func() { close(gate) }) }
		t.Cleanup(release)

		session := mux.Open(t.Context(), slowClose{Conn: a, release: gate}, mux.Options{})
		node := mux.Accept(t.Context(), n, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
			return nil, &mux.Refusal{Code: nodeapi.StreamNotFound}
		})

		held := &channel{incarnation: "incarnation-1", session: session,
			admit: func(context.Context) error { return nil }, dial: dials.Add(1)}
		b.install(t.Context(), interactive, held, registeredOne)

		// THE STOP IS UNDER WAY, its close of n1's channel held.
		stopped := make(chan struct{})

		go func() {
			b.closeAll()
			close(stopped)
		}()

		synctest.Wait()

		asked := func() (string, int, bool) {
			t.Error("a stopped book asked who is registered")

			return "", 0, false
		}

		own := make(chan struct{})

		go func() {
			b.dropSuperseded("n1", asked)
			close(own)
		}()

		other := make(chan struct{})

		go func() {
			b.dropSuperseded("n2", asked)
			close(other)
		}()

		synctest.Wait()

		select {
		case <-other:
		default:
			t.Error("another node's registration waited for n1's channel")
		}

		select {
		case <-own:
			t.Fatal("n1's registration returned while its channel was still closing")
		default:
		}

		release()
		synctest.Wait()

		for name, done := range map[string]chan struct{}{"n1's registration": own, "the stop": stopped} {
			select {
			case <-done:
			default:
				t.Errorf("%s never returned once the channel closed", name)
			}
		}

		_ = node.Close()
	})
}

// A CHANNEL'S CERTIFICATE PAST ITS NotAfter CLOSES IT, as a revoked one does: the handshake
// checked it once, and a channel outlives the handshake. Before then, the revocation list
// answers.
func TestAChannelsCertificatePastItsExpiryClosesIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	list := &recordedRevocations{}

	at := now
	admit := certificateAdmission("n1", leaf, list, func() time.Time { return at })

	if err := admit(t.Context()); err != nil {
		t.Fatalf("a certificate within its life answered %v", err)
	}

	at = now.Add(2 * time.Hour)

	if err := admit(t.Context()); !errors.Is(err, ErrChannelRevoked) {
		t.Fatalf("a certificate past its NotAfter answered %v, want ErrChannelRevoked", err)
	}

	list.mu.Lock()
	defer list.mu.Unlock()

	if len(list.asked) != 1 {
		t.Errorf("the revocation list was asked %d times; want once, the expired certificate needing no asking",
			len(list.asked))
	}
}

// A NODE FORGOTTEN AND REGISTERED AGAIN BY THE SAME PROCESS GOES ON FROM ITS DIAL NUMBER: a
// dial the process gave up on before it was forgotten is never taken after, while a new
// process numbers from one.
func TestADialNumberOutlivesTheNodeBeingForgotten(t *testing.T) {
	t.Parallel()

	p := archPlane(t, archNode("incarnation-1", config.ArchX64))

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, 5) == nil {
		t.Fatal("dial 5 was not taken")
	}

	p.ForgetForTest("n1")

	if _, _, ok := p.registeredFor("n1"); ok {
		t.Fatal("a forgotten node still reads as registered")
	}

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, 6) != nil {
		t.Error("a dial was taken for a forgotten node")
	}

	if _, err := p.Register(t.Context(), archNode("incarnation-1", config.ArchX64)); err != nil {
		t.Fatalf("register the same process again: %v", err)
	}

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, 3) != nil {
		t.Error("a dial the process gave up on before it was forgotten was taken after it registered again")
	}

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, 7) == nil {
		t.Error("the same process's next dial was refused")
	}

	if _, err := p.Register(t.Context(), archNode("incarnation-2", config.ArchX64)); err != nil {
		t.Fatalf("register a successor: %v", err)
	}

	if p.claimDial("n1", "incarnation-2", nodeapi.ChannelInteractive, 1) == nil {
		t.Error("a successor's first dial was refused for its predecessor's numbers")
	}
}

// A NODE FORGOTTEN WHILE ITS CHANNEL'S CERTIFICATE IS BEING ASKED ABOUT LOSES THE CHANNEL AT
// ONCE: the asking ends with the registration, and does not hold up the close until its
// own bound.
func TestAForgottenNodesChannelClosesDuringACertificateCheck(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := aPlaneWithNode()

		asking := make(chan struct{})

		c, _ := dialled(t, "incarnation-1")
		c.admit = func(ctx context.Context) error {
			close(asking)
			<-ctx.Done()

			return ctx.Err()
		}

		if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
			t.Fatal("the channel was not taken")
		}

		held, err := c.session.Open(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(readmitEvery + time.Second)
		<-asking

		p.mu.Lock()
		p.forgetNodeLocked(p.nodes["n1"])
		p.mu.Unlock()

		// NO TIME PASSES: the close is owed now, not at the asking's bound.
		synctest.Wait()

		if err := c.session.Err(); !errors.Is(err, mux.ErrClosed) {
			t.Fatalf("a forgotten node's channel answers %v while its certificate was asked about, want mux.ErrClosed", err)
		}

		if _, err := io.ReadAll(held); !errors.Is(err, mux.ErrClosed) {
			t.Errorf("the terminal on it ended with %v, want mux.ErrClosed", err)
		}
	})
}

// A CHANNEL WHOSE REGISTRATION ENDED IS NEVER CHOSEN AGAIN, even once the same process has
// registered again and before its watcher has closed it: nothing opens on it, it is not
// current, and a registration closes it.
func TestAChannelWhoseRegistrationEndedIsNeverChosen(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b channelBook

		ended := make(chan struct{})
		close(ended)

		c, _ := dialled(t, "incarnation-1")
		c.gone = ended

		// IN THE BOOK BY HAND, with no watcher to close it: only the predicate decides.
		b.channels = map[channelKey]*channel{interactive: c}

		if b.stillCurrent(interactive, c, registeredOne) {
			t.Error("a channel whose registration ended was called current")
		}

		answered := make(chan error, 1)

		go func() {
			got, err := b.current(t.Context(), interactive, registeredOne)
			if got == c {
				err = errors.New("the channel whose registration ended was chosen")
			}

			answered <- err
		}()

		time.Sleep(channelWait + time.Second)

		if err := <-answered; !errors.Is(err, ErrNoChannel) {
			t.Errorf("an open on a node whose only channel's registration ended answered %v, want ErrNoChannel", err)
		}

		b.dropSuperseded("n1", registeredOne)

		if err := c.session.Err(); !errors.Is(err, mux.ErrClosed) {
			t.Errorf("a registration left a channel whose registration ended open: %v", err)
		}
	})
}

// expiringRevocations is a revocation list during whose answer the certificate expires.
type expiringRevocations struct {
	Revocations

	during func()
	err    error
}

func (r *expiringRevocations) CertRevokedFor(context.Context, string, string, time.Time) (bool, error) {
	r.during()

	return false, r.err
}

// A CERTIFICATE THAT EXPIRES WHILE IT IS ASKED ABOUT IS EXPIRED, whatever the list answered,
// an error included; and with no list, the expiry is still asked about.
func TestACertificateThatExpiresDuringItsCheckIsExpired(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(9), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Second)}

	for name, listErr := range map[string]error{"not revoked": nil, "a list that cannot answer": errors.New("no answer")} {
		at := now
		list := &expiringRevocations{during: func() { at = now.Add(time.Minute) }, err: listErr}
		admit := certificateAdmission("n1", leaf, list, func() time.Time { return at })

		if err := admit(t.Context()); !errors.Is(err, ErrChannelRevoked) {
			t.Errorf("%s: a certificate that expired during its check answered %v, want ErrChannelRevoked", name, err)
		}
	}

	at := now.Add(time.Minute)
	if err := certificateAdmission("n1", leaf, nil, func() time.Time { return at })(t.Context()); !errors.Is(err, ErrChannelRevoked) {
		t.Errorf("with no revocation list, an expired certificate answered %v, want ErrChannelRevoked", err)
	}

	// THE HANDLER'S OWN, with a verified leaf and no list.
	expired := &x509.Certificate{SerialNumber: big.NewInt(10), NotBefore: now.Add(-2 * time.Hour),
		NotAfter: time.Now().Add(-time.Hour)}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/channels/interactive", http.NoBody)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{expired}}

	if err := (&handler{requireCert: true}).channelAdmission(r, "n1")(t.Context()); !errors.Is(err, ErrChannelRevoked) {
		t.Errorf("a handler with no revocation list admitted an expired certificate: %v", err)
	}
}

// A NODE THAT NEVER DIALLED LEAVES NOTHING WHEN IT IS FORGOTTEN: only a dial number is kept.
func TestANodeThatNeverDialledLeavesNoRecord(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()
	p.ForgetForTest("n1")

	p.regMu.Lock()
	_, kept := p.regs["n1"]
	p.regMu.Unlock()

	if kept {
		t.Error("a node that never dialled left its record behind")
	}
}

// AN OWNER'S START WHOSE ANSWER IS LOST IS OPENED ONCE (#1462): a node that resets the stream
// before answering it is could-not-tell, and the plane never opens it again for the same ask, since
// the open changes the guest.
func TestAnAgentStartWhoseAnswerIsLostIsOpenedOnce(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionAgentStart
	p.publishRegistration(p.nodes["n1"])

	planeEnd, nodeEnd := net.Pipe()
	session := mux.Open(t.Context(), planeEnd, mux.Options{})

	t.Cleanup(func() {
		_ = session.Close()
		_ = nodeEnd.Close()
	})

	var frames atomic.Int32

	// THE NODE, BY HAND: it counts every frame it is sent and resets the first stream it is opened.
	go func() {
		for {
			head := make([]byte, 9)
			if _, err := io.ReadFull(nodeEnd, head); err != nil {
				return
			}

			if _, err := io.CopyN(io.Discard, nodeEnd, int64(binary.BigEndian.Uint32(head[5:]))); err != nil {
				return
			}

			if frames.Add(1) == 1 {
				reset := []byte{7, head[1], head[2], head[3], head[4], 0, 0, 0, 1, mux.ResetLost}
				if _, err := nodeEnd.Write(reset); err != nil {
					return
				}
			}
		}
	}()

	c := &channel{incarnation: "incarnation-1", session: session, admit: func(context.Context) error { return nil },
		dial: dials.Add(1)}
	if !p.channels.install(t.Context(), interactive, c, p.registrationOf("n1")) {
		t.Fatal("the channel was not taken")
	}

	_, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgentRestart,
		Compute: "compute-1"})
	if !errors.Is(err, ErrStreamUnavailable) {
		t.Fatalf("an agent's start the node reset before answering answered %v, want ErrStreamUnavailable", err)
	}

	_ = session.Close()

	if n := frames.Load(); n != 1 {
		t.Fatalf("one ask of an agent's start sent the node %d frames, want its one open", n)
	}
}
