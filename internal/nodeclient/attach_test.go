package nodeclient_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay/mux"
)

// guestTerminal is a Compute whose guest is one end of a pipe the test holds the other end of.
type guestTerminal struct {
	*fakeCompute

	mu     sync.Mutex
	guests []net.Conn
	err    error
	asked  []string
	kinds  []nodeapi.StreamKind
}

func (g *guestTerminal) OpenGuestTerminal(_ context.Context, leaseID string) (io.ReadWriteCloser, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.asked = append(g.asked, leaseID)
	if g.err != nil {
		return nil, g.err
	}

	node, guest := net.Pipe()
	g.guests = append(g.guests, guest)

	return node, nil
}

// OpenStream answers a relay stream as node.Runner does for a job's terminal, with the
// terminal's error as the refusal's reason so both paths can be held to one text.
func (g *guestTerminal) OpenStream(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	g.mu.Lock()
	g.kinds = append(g.kinds, open.Kind)
	g.mu.Unlock()

	if open.Kind != nodeapi.StreamJobTerminal {
		return nil, &mux.Refusal{Code: nodeapi.StreamUnknownKind}
	}

	stream, err := g.OpenGuestTerminal(ctx, open.Lease)
	if err != nil {
		return nil, &mux.Refusal{Code: nodeapi.StreamUnavailable, Reason: err.Error()}
	}

	return stream, nil
}

func (g *guestTerminal) guest(t *testing.T) net.Conn {
	t.Helper()

	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.guests) == 0 {
		t.Fatal("no guest was opened")
	}

	return g.guests[len(g.guests)-1]
}

func (g *guestTerminal) streamKinds() []nodeapi.StreamKind {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([]nodeapi.StreamKind(nil), g.kinds...)
}

// bothPaths are a node on the relay channel and one a version below it, which still dials one
// connection back per terminal on command: the channel is what the newer pairing uses, and the
// command is still what an older node gets.
var bothPaths = map[string]int{
	"on the relay channel":   nodeapi.VersionRelayChannel,
	"by a command, below it": nodeapi.VersionRelayChannel - 1,
}

// A TERMINAL REACHES ITS GUEST, carrying bytes both ways, and closing either end ends the
// other. Through a real plane, a real client and a real upgrade: the connection is what
// net/http hands back, which a fake of it would not prove.
func TestAStreamReachesTheGuest(t *testing.T) {
	t.Parallel()

	for name, ceiling := range bothPaths {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, c := harnessWithCommandTimeout(t, 30*time.Second)
			c.SetWireCeilingForTest(ceiling)

			compute := &guestTerminal{fakeCompute: &fakeCompute{}}
			runLoopWith(t, c, compute, 1)
			waitFor(t, func() bool { return len(p.Nodes()) == 1 })

			// THE CLIENT PUBLISHES ITS WIRE after the plane lists the node, so it is waited for.
			waitFor(t, func() bool { return c.WireVersion() != 0 })

			if got := c.WireVersion(); got != ceiling {
				t.Fatalf("the node registered at %d, want %d", got, ceiling)
			}

			stream, err := p.OpenGuestStream(t.Context(), p.Nodes()[0], "lease-1")
			if err != nil {
				t.Fatalf("OpenGuestStream: %v", err)
			}
			defer stream.Close()

			if compute.asked[0] != "lease-1" {
				t.Errorf("the node opened %v", compute.asked)
			}

			// THE PATH IS THE ONE THE VERSION SAYS: a stream on the channel names its kind, and a
			// command reaches the terminal without one.
			kinds := compute.streamKinds()

			switch {
			case ceiling >= nodeapi.VersionRelayChannel && (len(kinds) != 1 || kinds[0] != nodeapi.StreamJobTerminal):
				t.Errorf("on the relay channel the node was asked for %v, want one job terminal", kinds)
			case ceiling < nodeapi.VersionRelayChannel && len(kinds) != 0:
				t.Errorf("below the relay channel the node was asked for relay streams %v", kinds)
			}

			guest := compute.guest(t)
			deadline := time.Now().Add(30 * time.Second)
			if err := guest.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}

			sent := make(chan error, 1)
			go func() {
				_, err := stream.Write([]byte("from the operator"))
				sent <- err
			}()

			got := make([]byte, len("from the operator"))
			if _, err := io.ReadFull(guest, got); err != nil || string(got) != "from the operator" {
				t.Fatalf("the guest read %q, %v", got, err)
			}
			if err := <-sent; err != nil {
				t.Fatalf("write: %v", err)
			}

			go func() { _, _ = guest.Write([]byte("from the guest")) }() //nolint:errcheck // the read at the other end is what is checked

			back := make([]byte, len("from the guest"))
			if _, err := io.ReadFull(stream, back); err != nil || string(back) != "from the guest" {
				t.Fatalf("the operator read %q, %v", back, err)
			}

			// THE GUEST GOING IS THE STREAM ENDING: a VM destroyed under a session ends the session.
			if err := guest.Close(); err != nil {
				t.Fatal(err)
			}

			ended := make(chan error, 1)
			go func() {
				_, err := stream.Read(make([]byte, 1))
				ended <- err
			}()

			select {
			case err := <-ended:
				if err == nil {
					t.Error("a stream read after its guest went answered no error")
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the stream outlived its guest")
			}
		})
	}
}

// WHAT THE NODE COULD NOT REACH IS THE ANSWER, and takes no slot for good: more refusals than
// either path holds streams.
func TestAGuestThatCannotBeReachedSaysSo(t *testing.T) {
	t.Parallel()

	for name, ceiling := range bothPaths {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, c := harnessWithCommandTimeout(t, 30*time.Second)
			c.SetWireCeilingForTest(ceiling)

			compute := &guestTerminal{fakeCompute: &fakeCompute{}, err: errors.New("nothing is serving a terminal")}
			runLoopWith(t, c, compute, 1)
			waitFor(t, func() bool { return len(p.Nodes()) == 1 })

			for range 16 {
				_, err := p.OpenGuestStream(t.Context(), p.Nodes()[0], "lease-1")
				if err == nil {
					t.Fatal("a guest that could not be reached opened")
				}

				// ON THE CHANNEL, THE CODE IS THE ANSWER and nothing the node wrote is shown,
				// since a faulty node could write anything there; by a command, the node's
				// own words are the answer, as they always were.
				switch {
				case ceiling >= nodeapi.VersionRelayChannel && !errors.Is(err, nodeplane.ErrStreamUnavailable):
					t.Fatalf("on the relay channel the answer was %v, want ErrStreamUnavailable", err)
				case ceiling >= nodeapi.VersionRelayChannel && containsText(err, "nothing is serving a terminal"):
					t.Fatalf("on the relay channel the answer quoted the node: %v", err)
				case ceiling < nodeapi.VersionRelayChannel && !containsText(err, "nothing is serving a terminal"):
					t.Fatalf("by a command the answer was %v", err)
				}
			}
		})
	}
}

// A NODE WHOSE COMPUTE HAS NO TERMINALS SAYS SO, and the loop goes on.
func TestANodeWithNoTerminalsSaysSo(t *testing.T) {
	t.Parallel()

	for name, ceiling := range bothPaths {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, c := harnessWithCommandTimeout(t, 30*time.Second)
			c.SetWireCeilingForTest(ceiling)
			runLoopWith(t, c, &fakeCompute{}, 1)
			waitFor(t, func() bool { return len(p.Nodes()) == 1 })

			if _, err := p.OpenGuestStream(t.Context(), p.Nodes()[0], "lease-1"); err == nil {
				t.Error("a node with no terminals opened one")
			}

			if err := p.NewRunner().Destroy(t.Context(), 42); err != nil {
				t.Errorf("the loop did not go on: %v", err)
			}
		})
	}
}

// A STREAM NOBODY ASKED FOR IS REFUSED, whatever the node presents.
func TestAStreamNobodyAskedForIsRefused(t *testing.T) {
	t.Parallel()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	runLoopWith(t, c, &fakeCompute{}, 1)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	if _, err := c.DialStream(t.Context(), "no-such-stream", "no-such-token"); err == nil {
		t.Error("a stream no command asked for was taken")
	}
}

// A NODE BELOW THE RELAY CHANNEL HAS NONE, and a stream that only a channel can carry says
// so by its sentinel rather than waiting for one.
func TestANodeBelowTheChannelHasNone(t *testing.T) {
	t.Parallel()

	for name, ceiling := range bothPaths {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// THE NODE'S DIALS ARE COUNTED AT THE PLANE, so a node below the channel that
			// dialled one anyway is seen, whatever the plane answers it.
			var dials atomic.Int64

			p, c := harnessBehind(t, 30*time.Second, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "/channels/") {
						dials.Add(1)
					}

					next.ServeHTTP(w, r)
				})
			})
			c.SetWireCeilingForTest(ceiling)

			// THE LOOP'S OWN DECISION, reported as it is made, so the count is read after
			// the node decided whether to dial.
			decided := make(chan bool, 1)

			runLoopWithOptions(t, c, &guestTerminal{fakeCompute: &fakeCompute{}}, 1, func(o *nodeclient.LoopOptions) {
				nodeclient.SetChannelDecidedHookForTest(o, func(d bool) {
					select {
					case decided <- d:
					default:
					}
				})
			})
			waitFor(t, func() bool { return len(p.Nodes()) == 1 && c.WireVersion() != 0 })

			dialling := <-decided
			if want := ceiling >= nodeapi.VersionRelayChannel; dialling != want {
				t.Fatalf("at wire %d the node decided to dial a channel: %t, want %t", ceiling, dialling, want)
			}

			if dialling {
				// THE CONTROL: at the channel's version the node dials it, so the count
				// below is a count that can move.
				waitFor(t, func() bool { return dials.Load() > 0 })

				return
			}

			began := time.Now()

			_, err := p.OpenNodeStream(t.Context(), p.Nodes()[0], nodeapi.StreamOpen{
				Kind: nodeapi.StreamWorkspacePort, Compute: strings.Repeat("a", 32), Port: 3000,
			})
			if !errors.Is(err, nodeplane.ErrChannelTooOld) || !errors.Is(err, nodeplane.ErrNoChannel) {
				t.Fatalf("a stream to a node below the channel answered %v", err)
			}

			if waited := time.Since(began); waited > 2*time.Second {
				t.Errorf("the answer waited %s for a channel that version never dials", waited)
			}

			if n := dials.Load(); n != 0 {
				t.Errorf("a node below the channel's version dialled one %d times", n)
			}
		})
	}
}

// THE CHANNEL COMES BACK: a plane that closed every channel (a controller stopping, a
// dropped connection) is dialled again, and the next terminal opens on the new one.
func TestADroppedChannelIsDialledAgain(t *testing.T) {
	t.Parallel()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	compute := &guestTerminal{fakeCompute: &fakeCompute{}}
	runLoopWith(t, c, compute, 1)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	first, err := p.OpenGuestStream(t.Context(), p.Nodes()[0], "lease-1")
	if err != nil {
		t.Fatalf("the first terminal: %v", err)
	}

	p.DropChannelsForTest()

	// THE OPEN STREAM WENT WITH ITS CHANNEL.
	if _, err := io.ReadAll(first); err == nil {
		t.Error("a stream outlived its channel's close with no error")
	}

	second, err := p.OpenGuestStream(t.Context(), p.Nodes()[0], "lease-2")
	if err != nil {
		t.Fatalf("a terminal after the channel was dialled again: %v", err)
	}
	defer second.Close()

	compute.mu.Lock()
	asked := append([]string(nil), compute.asked...)
	compute.mu.Unlock()

	if len(asked) != 2 || asked[1] != "lease-2" {
		t.Errorf("the node opened %v", asked)
	}
}

// ONLY THE PROCESS REGISTERED NOW MAY DIAL A CHANNEL: every stream opened on one reaches
// what that process holds, so a superseded process, which shares the node's name and its
// certificate, is refused by the wire's fence before anything is taken.
func TestASupersededProcessCannotDialAChannel(t *testing.T) {
	t.Parallel()

	// REGISTERED, NOT RUN: a loop superseded mid-test would be a second thing under test.
	_, c := harnessWithCommandTimeout(t, 30*time.Second)

	if err := c.Register(t.Context(), nodeclient.Registration{
		Provider: config.ProviderDocker, Deployment: deployment, VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("the first process could not register: %v", err)
	}

	successor, err := nodeclient.New(nodeclient.Options{Base: c.BaseForTest(), Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}

	if err := successor.Register(t.Context(), nodeclient.Registration{
		Provider: config.ProviderDocker, Deployment: deployment, VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("the successor could not register: %v", err)
	}

	conn, err := c.DialChannel(t.Context(), nodeapi.ChannelInteractive)
	if err == nil {
		_ = conn.Close()
		t.Fatal("a superseded process dialled a relay channel")
	}

	if !containsText(err, "409") {
		t.Errorf("the refusal was %v, want the wire's superseded answer", err)
	}

	conn, err = successor.DialChannel(t.Context(), nodeapi.ChannelInteractive)
	if err != nil {
		t.Fatalf("the current process could not dial a relay channel: %v", err)
	}

	_ = conn.Close()

	if _, err := successor.DialChannel(t.Context(), "screens-for-everyone"); err == nil || !containsText(err, "404") {
		t.Errorf("a class nobody serves answered %v", err)
	}
}

var _ nodeclient.StreamOpener = (*guestTerminal)(nil)

func containsText(err error, text string) bool { return strings.Contains(err.Error(), text) }

// A NODE WHOSE HTTP CLIENT HAS A TIMEOUT STILL DIALS ITS CHANNEL, and keeps its timeout: the
// upgrade is bounded by its own handshake, and a client Timeout would otherwise hand back a
// channel that cannot be written to.
func TestAClientWithATimeoutStillDialsItsChannel(t *testing.T) {
	t.Parallel()

	_, c := harnessWithCommandTimeout(t, 30*time.Second)

	client := &http.Client{Timeout: time.Minute}

	timed, err := nodeclient.New(nodeclient.Options{Base: c.BaseForTest(), Node: "n1", HTTP: client})
	if err != nil {
		t.Fatal(err)
	}

	if err := timed.Register(t.Context(), nodeclient.Registration{
		Provider: config.ProviderDocker, Deployment: deployment, VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	conn, err := timed.DialChannel(t.Context(), nodeapi.ChannelInteractive)
	if err != nil {
		t.Fatalf("a client with a Timeout could not dial its channel: %v", err)
	}

	// THE CHANNEL CARRIES BYTES: the plane's side writes a frame of its own once it is
	// taken, a ping, within its keepalive; a write from this side is what was refused before.
	if _, err := conn.Write([]byte{8, 0, 0, 0, 0, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0, 1}); err != nil {
		t.Errorf("the channel could not be written to: %v", err)
	}

	_ = conn.Close()

	if client.Timeout != time.Minute {
		t.Errorf("dialling changed the node's client's Timeout to %v", client.Timeout)
	}
}

// A NODE DIALS ITS BULK CHANNEL ONLY AT THE BROWSER SESSIONS' WIRE (#1022), beside its
// interactive one, and a browser session's live view reaches it there: below the wire it
// dials the interactive channel alone, which an older plane serves.
func TestANodeDialsItsBulkChannelOnlyAtTheBrowserSessionsWire(t *testing.T) {
	t.Parallel()

	for name, ceiling := range map[string]int{
		"at the browser sessions' wire": nodeapi.VersionBrowserSessions,
		"below it":                      nodeapi.VersionBrowserSessions - 1,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var interactive, bulk atomic.Int64

			p, c := harnessBehind(t, 30*time.Second, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/channels/interactive"):
						interactive.Add(1)
					case strings.HasSuffix(r.URL.Path, "/channels/bulk"):
						bulk.Add(1)
					}

					next.ServeHTTP(w, r)
				})
			})
			c.SetWireCeilingForTest(ceiling)

			compute := &guestTerminal{fakeCompute: &fakeCompute{}}
			runLoopWith(t, c, compute, 1)
			waitFor(t, func() bool { return len(p.Nodes()) == 1 && interactive.Load() > 0 })

			view := nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserView, Compute: strings.Repeat("a", 32)}

			if ceiling < nodeapi.VersionBrowserSessions {
				if _, err := p.OpenNodeStream(t.Context(), p.Nodes()[0], view); !errors.Is(err,
					nodeplane.ErrChannelTooOld) {
					t.Errorf("a live view to a node below the wire answered %v, want ErrChannelTooOld", err)
				}

				if n := bulk.Load(); n != 0 {
					t.Errorf("a node below the browser sessions' wire dialled its bulk channel %d times", n)
				}

				return
			}

			waitFor(t, func() bool { return bulk.Load() > 0 })

			// THE VIEW IS ASKED OF THE NODE, on its bulk channel, which refuses it as this
			// compute refuses every kind but a job's terminal.
			if _, err := p.OpenNodeStream(t.Context(), p.Nodes()[0], view); !errors.Is(err,
				nodeplane.ErrStreamUnknownKind) {
				t.Errorf("a live view answered %v, want the node's own refusal", err)
			}

			if kinds := compute.streamKinds(); len(kinds) != 1 || kinds[0] != nodeapi.StreamBrowserView {
				t.Errorf("the node was asked %v, want the live view once", kinds)
			}
		})
	}
}
