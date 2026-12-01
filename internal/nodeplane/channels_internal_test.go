package nodeplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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
	"time"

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

	return &channel{incarnation: incarnation, session: plane, admit: func(context.Context) error { return nil }}, n
}

var interactive = channelKey{node: "n1", class: "interactive"}

// registeredAs is a node whose registered process the test sets, at the channel's wire.
type registeredAs struct {
	mu          sync.Mutex
	incarnation string
}

func (r *registeredAs) set(incarnation string) {
	r.mu.Lock()
	r.incarnation = incarnation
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
	if !b.install(interactive, old, reg.get) {
		t.Fatal("the registered process's channel was not taken")
	}

	reg.set("incarnation-2")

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
	b.install(interactive, fresh, reg.get)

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
	b.install(interactive, successor, reg.get)

	late, _ := dialled(t, "incarnation-1")
	if b.install(interactive, late, reg.get) {
		t.Fatal("a superseded process's dial was taken in place of the successor's")
	}

	if got, err := b.current(t.Context(), interactive, reg.get); err != nil || got != successor {
		t.Fatalf("after a late dial the book answered %v, %v; want the successor's channel", got, err)
	}

	if successor.session.Draining() || successor.session.Err() != nil {
		t.Error("a late dial drained or closed the successor's channel")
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
	reg.set("incarnation-2")

	successor, _ := dialled(t, "incarnation-2")
	b.install(interactive, successor, reg.get)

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
	b.install(interactive, c, reg.get)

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

// A CHANNEL DIALLED AGAIN REPLACES THE OLD ONE FOR NEW OPENS, and the old one carries what
// it carries, past its retirement's checks, until its last stream ends: a person's terminal
// is not cut because the node dialled again.
func TestAReplacedChannelDrainsBeforeItCloses(t *testing.T) {
	t.Parallel()

	var b channelBook

	reg := &registeredAs{incarnation: "incarnation-1"}

	old, _ := dialled(t, "incarnation-1")
	b.install(interactive, old, registeredOne)

	stream, err := old.session.Open(t.Context(), []byte("a terminal"))
	if err != nil {
		t.Fatal(err)
	}

	fresh, _ := dialled(t, "incarnation-1")
	b.install(interactive, fresh, registeredOne)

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
	b.install(interactive, first, registeredOne)

	stream, err := first.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	second, _ := dialled(t, "incarnation-1")
	b.install(interactive, second, registeredOne)

	// A STREAM HELD ON THE SECOND TOO, so it stays because it carries one, not by luck.
	held, err := second.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	third, _ := dialled(t, "incarnation-1")
	b.install(interactive, third, registeredOne)

	select {
	case <-first.session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a third channel left the oldest open")
	}

	if err := second.session.Err(); err != nil {
		t.Fatalf("the channel draining behind the newest was closed: %v", err)
	}

	roundTrips(t, held, "the second still carries")
}

// A STOPPING PLANE CLOSES EVERY CHANNEL, the draining ones too, and refuses one dialled
// after: a connection hijacked while it stopped would otherwise outlive it.
func TestAStoppingPlaneClosesEveryChannelAndTakesNoMore(t *testing.T) {
	t.Parallel()

	var b channelBook

	draining, _ := dialled(t, "incarnation-1")
	b.install(interactive, draining, registeredOne)

	stream, err := draining.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	current, _ := dialled(t, "incarnation-1")
	b.install(interactive, current, registeredOne)

	b.closeAll()

	for name, c := range map[string]*channel{"the current channel": current, "the draining channel": draining} {
		select {
		case <-c.session.Done():
		case <-time.After(10 * time.Second):
			t.Errorf("%s outlived the plane's stop", name)
		}
	}

	late, _ := dialled(t, "incarnation-1")
	if b.install(interactive, late, registeredOne) {
		t.Error("a channel dialled after the plane stopped was taken")
	}
}

// A CHANNEL THAT ENDS IS FORGOTTEN, so an open waits for the next one rather than failing
// on a closed session.
func TestAnEndedChannelIsForgotten(t *testing.T) {
	t.Parallel()

	var b channelBook

	c, n := dialled(t, "incarnation-1")
	b.install(interactive, c, registeredOne)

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

	return p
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
	p.channels.install(interactive, c, p.registrationOf("n1"))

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

			p.channels.install(interactive, old, p.registrationOf("n1"))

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
			if !p.channels.install(interactive, successor, p.registrationOf("n1")) {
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

// A NODE DIALLING AGAIN AFTER ITS CURRENT CHANNEL DROPPED KEEPS THE ONE STILL DRAINING: there
// is room for it, and a terminal on it must not be cut because the channel after it dropped.
func TestARedialKeepsTheOnlyDrainingChannel(t *testing.T) {
	t.Parallel()

	var b channelBook

	first, _ := dialled(t, "incarnation-1")
	b.install(interactive, first, registeredOne)

	held, err := first.session.Open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	second, secondNode := dialled(t, "incarnation-1")
	b.install(interactive, second, registeredOne)

	// THE CURRENT CHANNEL DROPS, and is forgotten.
	_ = secondNode.session.Close()

	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()

		return b.channels[interactive] == nil
	})

	third, _ := dialled(t, "incarnation-1")
	b.install(interactive, third, registeredOne)

	if err := first.session.Err(); err != nil {
		t.Fatalf("a redial after a dropped channel closed the one still draining: %v", err)
	}

	roundTrips(t, held, "the terminal on the draining channel still answers")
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
	leaf := &x509.Certificate{SerialNumber: big.NewInt(0x5e1f), NotBefore: notBefore}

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
