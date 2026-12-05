package edge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// viewToken is the one token the fake's session s1 opens with.
var viewToken = webauth.LiveViewTokenPrefix + strings.Repeat("T", mintedTokenChars)

// fakeViews is a view source whose one session is s1, opened by viewToken alone, its
// stream one end of a pipe whose other end is the engine the test plays.
type fakeViews struct {
	mu      sync.Mutex
	engine  net.Conn
	life    context.Context
	stop    context.CancelFunc
	input   bool
	asked   int
	opened  int
	ended   int
	aborted int
	closed  int
	// marked counts the opens recorded through the stream's Opened, and markErr is what
	// each answers.
	marked  int
	markErr error
	// markHook, when set, runs as an open is recorded.
	markHook func()
	// during, when set, runs as a view opens, after the edge holds its grant.
	during func()
	// opensUntil and keyExpires are what the token and its key say, by the source's clock,
	// which is skew from this one.
	opensUntil, keyExpires time.Time
	skew                   time.Duration
	// revoked is the tokens revoked, as the source's revocation query answers them.
	revoked []EndedSession
	// lostErr, when set, is what a read of the stream's end answers in place of its end,
	// and writeErr what each write to it answers.
	lostErr, writeErr error
	// holdAbort, when set, holds the stream's reset until it is closed.
	holdAbort chan struct{}
	// readEntered, when set, is told as each read of the stream's end begins how many
	// bytes the reads before it took; consumed counts them.
	readEntered func(consumed int)
	consumed    int
	// origins are each session's embed origins, originsErr what their read answers in
	// their place, originsLate how long that read takes, whatever its context says, and
	// originsAsked counts the reads.
	origins      map[string][]string
	originsErr   error
	originsLate  time.Duration
	originsAsked int
	// originsGate, when set, holds every read until it is closed, whatever its context
	// says, and originsDone counts the reads that returned.
	originsGate chan struct{}
	originsDone int
}

func (f *fakeViews) EmbedOrigins(_ context.Context, id string) ([]string, error) {
	f.mu.Lock()
	f.originsAsked++
	late, err, origins, gate := f.originsLate, f.originsErr, f.origins[id], f.originsGate
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.originsDone++
		f.mu.Unlock()
	}()

	// AN ANSWER THAT COMES LATE, AND WHOLE: the edge must refuse it by the time itself.
	time.Sleep(late)

	if gate != nil {
		<-gate
	}

	// A FAILED READ ANSWERS WHAT IT HOLDS BESIDE ITS ERROR: the edge must refuse it by the
	// error, not by an empty list.
	return append([]string{}, origins...), err
}

func (f *fakeViews) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return time.Now().Add(f.skew)
}

func newFakeViews(base context.Context, input bool) *fakeViews {
	life, stop := context.WithCancel(base)

	return &fakeViews{life: life, stop: stop, input: input, opensUntil: time.Now().Add(100 * 365 * 24 * time.Hour)}
}

func (f *fakeViews) ResolveView(_ context.Context, id, hash string) (ViewRef, *api.Refusal) {
	f.mu.Lock()
	f.asked++
	f.mu.Unlock()

	if id != "s1" || hash != webauth.HashOf(viewToken) {
		return ViewRef{}, refuseLiveView
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return ViewRef{SessionID: "s1", ApplicationID: appID, KeyID: keyID, ViewID: "v1", Input: f.input,
		OpensUntil: f.opensUntil, KeyExpiresAt: f.keyExpires}, nil
}

func (f *fakeViews) OpenView(_ context.Context, _ ViewRef) (*ViewStream, *api.Refusal) {
	if f.during != nil {
		f.during()
	}

	near, far := net.Pipe()

	f.mu.Lock()
	f.engine = far
	f.opened++
	f.mu.Unlock()

	return &ViewStream{Stream: &viewCloseCounted{Conn: near, f: f}, Life: f.life, End: func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}, Abort: func() {
		f.mu.Lock()
		hold := f.holdAbort
		f.mu.Unlock()

		if hold != nil {
			<-hold
		}

		f.mu.Lock()
		f.aborted++
		f.mu.Unlock()

		_ = near.Close()
	}, Opened: func(context.Context) error {
		f.mu.Lock()
		hook := f.markHook
		f.marked++
		err := f.markErr
		f.mu.Unlock()

		if hook != nil {
			hook()
		}

		return err
	}}, nil
}

// marks is how many opens were recorded.
func (f *fakeViews) marks() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.marked
}

func (f *fakeViews) ViewsRevokedSince(_ context.Context, since time.Time, after string, _ int,
) ([]EndedSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []EndedSession

	for _, r := range f.revoked {
		if r.EndedAt.After(since) || (r.EndedAt.Equal(since) && r.ID > after) {
			out = append(out, r)
		}
	}

	return out, nil
}

func (f *fakeViews) ViewsStanding(_ context.Context, ids []string, _ time.Time) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := map[string]bool{}
	for _, id := range ids {
		out[id] = !slices.ContainsFunc(f.revoked, func(r EndedSession) bool { return r.ID == id })
	}

	return out, nil
}

// viewCloseCounted is a view's stream end whose ordinary closes the fake counts.
type viewCloseCounted struct {
	net.Conn

	f *fakeViews
}

func (c *viewCloseCounted) Close() error {
	c.f.mu.Lock()
	c.f.closed++
	c.f.mu.Unlock()

	return c.Conn.Close()
}

func (c *viewCloseCounted) Write(p []byte) (int, error) {
	c.f.mu.Lock()
	failed := c.f.writeErr
	c.f.mu.Unlock()

	if failed != nil {
		return 0, failed
	}

	return c.Conn.Write(p)
}

func (c *viewCloseCounted) Read(p []byte) (int, error) {
	c.f.mu.Lock()
	entered, consumed := c.f.readEntered, c.f.consumed
	c.f.mu.Unlock()

	if entered != nil {
		entered(consumed)
	}

	n, err := c.Conn.Read(p)

	c.f.mu.Lock()
	c.f.consumed += n
	c.f.mu.Unlock()

	c.f.mu.Lock()
	lost := c.f.lostErr
	c.f.mu.Unlock()

	if errors.Is(err, io.EOF) && lost != nil {
		return n, lost
	}

	return n, err
}

func (f *fakeViews) counts() (asked, ended, aborted, closed int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.asked, f.ended, f.aborted, f.closed
}

// viewRig is an edge serving the view route over views, on a real listener.
type viewRig struct {
	*keyRig
	views *fakeViews
	url   string
}

func newViewRig(t *testing.T, input bool) *viewRig {
	t.Helper()

	return newViewRigIn(t, t.Context(), input)
}

// newViewRigIn is newViewRig on an edge whose life is base.
func newViewRigIn(t *testing.T, base context.Context, input bool) *viewRig {
	t.Helper()

	r := &keyRig{rig: newRig(t, nil), keys: newMemKeys()}
	views := newFakeViews(context.WithoutCancel(base), input)
	t.Cleanup(views.stop)

	srv, err := New(base, Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		Applications: &ApplicationOptions{Store: r.keys}, Views: views, ViewBandwidth: 3 << 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// THE BUDGET A VIEW IS PACED TO IS THE ONE THE EDGE WAS GIVEN, not the default.
	if srv.views.budget != 3<<20 {
		t.Fatalf("the views are paced to %d bytes a second, want the %d the edge was given", srv.views.budget, 3<<20)
	}

	r.srv, r.h = srv, srv.Handler()

	ts := httptest.NewServer(r.h)
	t.Cleanup(ts.Close)

	return &viewRig{keyRig: r, views: views, url: ts.URL}
}

// open dials session s1's view offering token, as a viewer's browser does.
func (vr *viewRig) open(t *testing.T, token string) (*websocket.Stream, error) {
	t.Helper()

	s, resp, err := websocket.DialOffering(t.Context(), "ws"+strings.TrimPrefix(vr.url, "http")+
		"/api/v1/browser/sessions/s1/view", []string{api.LiveViewSubprotocol, api.LiveViewTokenProtocol + token},
		api.LiveViewSubprotocol, nil, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
	}

	return s, err
}

func (vr *viewRig) engineEnd(t *testing.T) net.Conn {
	t.Helper()

	var e net.Conn

	waitFor(t, func() bool {
		vr.views.mu.Lock()
		defer vr.views.mu.Unlock()

		e = vr.views.engine

		return e != nil
	})

	return e
}

// frame is one live-view frame of kind and payload.
func frame(kind byte, payload string) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], uint32(len(payload)))
	copy(b[5:], payload)

	return b
}

// A VIEW CARRIES THE ENGINE'S FRAMES TO ITS VIEWER, AND THE VIEWER'S TO THE ENGINE ONLY FOR
// A TOKEN OF INPUT: a token of view sends nothing on.
func TestAViewCarriesItsFramesByItsTokensMode(t *testing.T) {
	t.Parallel()

	for _, input := range []bool{false, true} {
		vr := newViewRig(t, input)

		s, err := vr.open(t, viewToken)
		if err != nil {
			t.Fatalf("input %t: open: %v", input, err)
		}

		engine := vr.engineEnd(t)

		// THE ENGINE'S FRAME, whole, as one message.
		sent := frame('f', "a screencast's frame")
		go func() { _, _ = engine.Write(sent) }() //nolint:errcheck // the viewer's read says

		got := make([]byte, len(sent))
		if _, err := io.ReadFull(s, got); err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("input %t: the viewer read %q (%v)", input, got, err)
		}

		// THE VIEWER'S FRAME, then a message that is no frame, which ends the view: what the
		// engine read before the end is all it was sent.
		read := make(chan []byte, 1)

		go func() {
			b, _ := io.ReadAll(engine) //nolint:errcheck // what it read is the assertion; a pipe's end is EOF
			read <- b
		}()

		typed := frame('x', `{"page":"p1","text":"hello"}`)
		if _, err := s.Write(typed); err != nil {
			t.Fatal(err)
		}

		if _, err := s.Write([]byte("no frame")); err != nil {
			t.Fatal(err)
		}

		select {
		case b := <-read:
			if want := map[bool]string{false: "", true: string(typed)}[input]; string(b) != want {
				t.Errorf("input %t: the engine was sent %q, want %q", input, b, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("input %t: the view never ended", input)
		}
	}
}

// WHAT A VIEW MAY BE IS DECIDED BEFORE ITS TOKEN IS READ, AND ITS TOKEN IS ITS ONE
// CREDENTIAL: anything but a GET, an Authorization beside it, a handshake that offers no
// live view, and a token missing, malformed or offered twice are refused, the source
// never asked; a token the source does not know is refused as no such view.
func TestAViewIsRefusedBeforeItsTokenIsRead(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)

	handshake := "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n"
	offer := "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + ", " + api.LiveViewTokenProtocol + viewToken + "\r\n"

	for name, tc := range map[string]struct {
		request string
		want    string
	}{
		"a POST":                     {"POST /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + offer, "405"},
		"a bearer beside":            {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + offer + "Authorization: Bearer " + appKey + "\r\n", "400"},
		"no live view":               {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewTokenProtocol + viewToken + "\r\n", "400"},
		"no token":                   {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + "\r\n", "404"},
		"a short token":              {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + ", " + api.LiveViewTokenProtocol + "blv_short\r\n", "404"},
		"another kind of token":      {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + ", " + api.LiveViewTokenProtocol + "bak_" + strings.Repeat("T", mintedTokenChars) + "\r\n", "404"},
		"a token with more after it": {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + ", " + api.LiveViewTokenProtocol + viewToken + "!x\r\n", "404"},
		"two tokens":                 {"GET /api/v1/browser/sessions/s1/view HTTP/1.1\r\n" + handshake + offer + "Sec-WebSocket-Protocol: " + api.LiveViewTokenProtocol + viewToken + "\r\n", "404"},
		"a token in the URL alone":   {"GET /api/v1/browser/sessions/s1/view?token=" + viewToken + " HTTP/1.1\r\n" + handshake + "Sec-WebSocket-Protocol: " + api.LiveViewSubprotocol + "\r\n", "404"},
	} {
		if status := vr.raw(t, tc.request); !strings.Contains(status, " "+tc.want+" ") {
			t.Errorf("%s: answered %q, want %s", name, status, tc.want)
		}
	}

	if asked, _, _, _ := vr.views.counts(); asked != 0 {
		t.Errorf("the source was asked %d times for views refused before their token was read", asked)
	}

	if _, err := vr.open(t, webauth.LiveViewTokenPrefix+strings.Repeat("U", mintedTokenChars)); err == nil {
		t.Error("a token the source does not know opened a view")
	}
}

// raw sends request as it is and answers the edge's status line.
func (vr *viewRig) raw(t *testing.T, request string) string {
	t.Helper()

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", strings.TrimPrefix(vr.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(conn, strings.Replace(request, "HTTP/1.1\r\n", "HTTP/1.1\r\nHost: billet.example.com\r\n",
		1)+"\r\n"); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read the status: %v", err)
	}

	return strings.TrimSpace(line)
}

// A VIEW ENDS WITH ITS TOKEN, ITS KEY AND ITS SESSION, the viewer told which by its close
// code, and the relay reset at every end, never closed, so input queued at the node
// never reaches the browser after its authority ended.
func TestAViewEndsWithItsTokenItsKeyAndItsSession(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		end  func(*viewRig)
		code int
	}{
		"its token revoked":   {func(vr *viewRig) { vr.srv.views.held.end("v1") }, websocket.CloseAuthorisationEnded},
		"its key revoked":     {func(vr *viewRig) { vr.srv.keys.end(keyID) }, websocket.CloseAuthorisationEnded},
		"its session stopped": {func(vr *viewRig) { vr.views.stop() }, websocket.CloseMoved},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, true)

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			vr.engineEnd(t)

			tc.end(vr)

			done := make(chan error, 1)

			go func() {
				_, err := io.ReadAll(s)
				done <- err
			}()

			select {
			case err := <-done:
				if got := websocket.CloseCode(err); got != tc.code {
					t.Errorf("the view closed with %d (%v), want %d", got, err, tc.code)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the view never ended")
			}

			waitFor(t, func() bool { _, ended, _, _ := vr.views.counts(); return ended == 1 })

			if _, _, aborted, closed := vr.views.counts(); aborted == 0 || closed != 0 {
				t.Errorf("the relay was aborted %d and closed %d times, want aborted alone", aborted, closed)
			}

			waitFor(t, func() bool {
				vr.srv.views.mu.Lock()
				defer vr.srv.views.mu.Unlock()

				return vr.srv.views.byApp[appID] == 0 && len(vr.srv.views.slots) == 0
			})
		})
	}
}

// AN ENGINE FRAME PAST THE BOUND ENDS THE VIEW rather than being held whole.
func TestAnEngineFramePastTheBoundEndsTheView(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	engine := vr.engineEnd(t)

	head := make([]byte, 5)
	head[0] = 'f'
	binary.BigEndian.PutUint32(head[1:], maxEngineFrame+1)

	go func() { _, _ = engine.Write(head) }() //nolint:errcheck // the viewer's read says

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a frame past the bound did not end the view")
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted >= 1 })
}

// A VIEW PAST ITS APPLICATION'S BOUND OPENS NOTHING: it is refused before its stream is
// opened, so it takes input from no viewer already holding it.
func TestAViewPastItsBoundOpensNothing(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	vr.srv.views.mu.Lock()
	vr.srv.views.byApp[appID] = viewPerApplication
	vr.srv.views.mu.Unlock()

	if _, err := vr.open(t, viewToken); err == nil {
		t.Fatal("a view past its application's bound opened")
	}

	if _, _, opened := vr.views.opens(); opened != 0 {
		t.Errorf("a view past its bound opened %d streams", opened)
	}
}

// A TOKEN THE WATCH ENDED WHILE ITS VIEW OPENED ADMITS NO UPGRADE: the grant is held
// before the stream opens and asked again just before the upgrade.
func TestATokenEndedWhileItsViewOpensAdmitsNone(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.views.during = func() { vr.srv.views.held.end("v1") }

	if _, err := vr.open(t, viewToken); err == nil {
		t.Fatal("a view whose token ended as it opened was upgraded")
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted == 1 })

	if got := vr.views.marks(); got != 0 {
		t.Errorf("a view the edge refused after its admission recorded %d opens", got)
	}
}

// A VIEW THE EDGE'S STOP ENDS SAYS SO, never that its token was revoked: the grant and
// the session's running end with the edge too.
func TestAViewTheEdgeStopsSaysSo(t *testing.T) {
	t.Parallel()

	base, stop := context.WithCancel(t.Context())
	defer stop()

	vr := newViewRigIn(t, base, false)
	vr.views.life, vr.views.stop = context.WithCancel(base)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	vr.engineEnd(t)
	stop()

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	// GOING AWAY READS AS THE STREAM'S CLEAN END to a client's stream, as a normal close
	// does; a token's revocation (4401) or a session stopped (4409) reads as an error
	// carrying its code.
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a view the edge's stop ended closed with %d (%v), want going away", websocket.CloseCode(err), err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view never ended")
	}
}

// A WRITE TO THE ENGINE THAT DOES NOT FINISH IN TIME IS ONE THAT FAILED.
func TestAWriteToTheEngineIsBounded(t *testing.T) {
	t.Parallel()

	near, far := net.Pipe()
	defer far.Close()
	defer near.Close()

	var wg sync.WaitGroup

	standing := func() bool { return false }

	if err := writeWithin(&wg, near, []byte("held"), 50*time.Millisecond, standing); !errors.Is(err, errWriteLate) {
		t.Errorf("a write nobody reads answered %v, want it late", err)
	}

	got := make(chan []byte, 1)

	go func() { b, _ := io.ReadAll(far); got <- b }() //nolint:errcheck // a reader alone

	// A VIEW ALREADY ENDED WRITES NOTHING, however soon after its write was asked.
	if err := writeWithin(&wg, near, []byte("ended"), 5*time.Second, func() bool { return true }); !errors.Is(err, errViewEnded) {
		t.Errorf("a write for a view that ended answered %v", err)
	}

	if err := writeWithin(&wg, near, []byte("read"), 5*time.Second, standing); err != nil {
		t.Errorf("a write that was read answered %v", err)
	}

	// THE WRITE LEFT WAITING IS JOINED, once something ends it: here the reader took it.
	wg.Wait()
	_ = near.Close()

	if b := <-got; string(b) != "heldread" {
		t.Errorf("the engine read %q, want the held write and the read one alone", b)
	}
}

func (f *fakeViews) opens() (asked, ended, opened int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.asked, f.ended, f.opened
}

// AN OPEN VIEW ENDS AT ITS KEY'S OWN EXPIRY, without waiting for the watch: its grant
// carries the key's deadline.
func TestAViewEndsAtItsKeysExpiry(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	// THE SOURCE'S CLOCK IS AN HOUR BEHIND THIS ONE: the key's expiry is what is left of it
	// by the source's clock, never a wall-clock time.
	vr.views.skew = -time.Hour
	vr.views.keyExpires = time.Now().Add(-time.Hour + 300*time.Millisecond)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	vr.engineEnd(t)

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if got := websocket.CloseCode(err); got != websocket.CloseAuthorisationEnded {
			t.Errorf("a view whose key expired closed with %d (%v), want %d", got, err, websocket.CloseAuthorisationEnded)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a view whose key expired never ended")
	}
}

// A TOKEN PAST ITS TIME AT THE HANDOVER ADMITS NO UPGRADE, and the stream opened for it
// is reset.
func TestATokenPastItsTimeAtTheHandoverAdmitsNone(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.views.opensUntil = time.Now().Add(-time.Second)

	if _, err := vr.open(t, viewToken); err == nil {
		t.Fatal("a token past its time opened a view")
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted == 1 })

	if got := vr.views.marks(); got != 0 {
		t.Errorf("a view the edge refused after its admission recorded %d opens", got)
	}
}

// AN ENGINE THAT STALLS, OR ENDS, MID-FRAME ENDS THE VIEW as a relay lost, never a frame
// finished short, and gives back its places: from a frame's first byte the whole of it
// is bounded, the read the engine stalled included.
func TestAnEngineThatStopsMidFrameEndsTheView(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		sent  []byte
		close bool
	}{
		"stalled in the head":            {sent: []byte{'f', 0}},
		"stalled in the payload":         {sent: append([]byte{'f', 0, 0, 0, 10}, "abc"...)},
		"ended before the payload's end": {sent: append([]byte{'f', 0, 0, 0, 10}, "abc"...), close: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, false)
			vr.srv.views.frameWait = 200 * time.Millisecond

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			engine := vr.engineEnd(t)

			go func() {
				_, _ = engine.Write(tc.sent) //nolint:errcheck // the viewer's read says
				if tc.close {
					_ = engine.Close()
				}
			}()

			done := make(chan error, 1)

			go func() {
				_, err := io.ReadAll(s)
				done <- err
			}()

			select {
			case err := <-done:
				if got := websocket.CloseCode(err); got != websocket.CloseRelayLost {
					t.Errorf("the view closed with %d (%v), want %d", got, err, websocket.CloseRelayLost)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the view never ended")
			}

			waitFor(t, func() bool {
				vr.srv.views.mu.Lock()
				defer vr.srv.views.mu.Unlock()

				return vr.srv.views.byApp[appID] == 0 && len(vr.srv.views.slots) == 0
			})
		})
	}
}

// A TOKEN REVOKED ENDS ITS OPEN VIEW THROUGH THE EDGE'S OWN WATCH: the revocation read
// from the source, the viewer told 4401, the relay reset and the view's places given back.
func TestATokenRevokedEndsItsViewThroughTheWatch(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	go vr.srv.Watch(ctx)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	vr.engineEnd(t)

	vr.views.mu.Lock()
	vr.views.revoked = append(vr.views.revoked, EndedSession{ID: "v1", EndedAt: time.Now()})
	vr.views.mu.Unlock()

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if got := websocket.CloseCode(err); got != websocket.CloseAuthorisationEnded {
			t.Errorf("the view closed with %d (%v), want %d", got, err, websocket.CloseAuthorisationEnded)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the watch never ended the view whose token was revoked")
	}

	waitFor(t, func() bool {
		_, ended, aborted, closed := vr.views.counts()
		return ended == 1 && aborted > 0 && closed == 0
	})
	waitFor(t, func() bool {
		vr.srv.views.mu.Lock()
		defer vr.srv.views.mu.Unlock()

		return vr.srv.views.byApp[appID] == 0 && len(vr.srv.views.slots) == 0
	})
}

// A VIEW IS JUDGED BY ITS SOURCE'S CLOCK AT THE HANDOVER: a token the source's time says
// has expired opens nothing, whatever this host's clock says.
func TestAViewIsJudgedByItsSourcesClock(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.views.skew = time.Hour
	vr.views.opensUntil = time.Now().Add(30 * time.Minute)

	if _, err := vr.open(t, viewToken); err == nil {
		t.Fatal("a token expired by its source's clock opened a view")
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted == 1 })
}

// AN ENGINE'S STREAM LOST BETWEEN FRAMES IS A RELAY LOST, never a clean close; one that
// ends by its end closes as usual.
func TestAnEngineLostBetweenFramesSaysSo(t *testing.T) {
	t.Parallel()

	for name, lost := range map[string]error{
		"lost":  errors.New("the relay was lost"),
		"ended": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, false)

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			vr.views.mu.Lock()
			vr.views.lostErr = lost
			vr.views.mu.Unlock()

			_ = vr.engineEnd(t).Close()

			done := make(chan error, 1)

			go func() {
				_, err := io.ReadAll(s)
				done <- err
			}()

			select {
			case err := <-done:
				// A CLEAN CLOSE READS AS THE STREAM'S END.
				if got := websocket.CloseCode(err); lost != nil && got != websocket.CloseRelayLost {
					t.Errorf("the view closed with %d (%v), want %d", got, err, websocket.CloseRelayLost)
				} else if lost == nil && err != nil {
					t.Errorf("the view that ended by its end closed with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the view never ended")
			}
		})
	}
}

// A VIEWER'S OWN FRAME THAT ENDS ITS VIEW IS NOT THE ENGINE'S FAULT: the reset that ends
// the engine's read is the view's own, and the viewer is never told the engine broke.
func TestAViewersOwnBadFrameIsNotTheEnginesFault(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	vr.engineEnd(t)

	if _, err := s.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if got := websocket.CloseCode(err); got == websocket.CloseRelayLost {
			t.Errorf("a view its viewer's frame ended closed with %d (%v)", got, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view never ended")
	}

	waitFor(t, func() bool { _, ended, _, _ := vr.views.counts(); return ended == 1 })
}

// NO BYTE THE ENGINE SENDS ONCE ITS VIEW'S GRANT ENDED IS CARRIED, though its frame began
// before: the rest of the payload, read after the grant ended, never reaches the viewer,
// and the frame is never finished.
func TestAFrameBegunBeforeItsGrantEndedIsNotCarriedPastIt(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	hold := make(chan struct{})

	var release sync.Once
	defer release.Do(func() { close(hold) })

	// THE READ AFTER THE FRAME'S HEAD AND ITS FIRST THREE BYTES, which the rest arrives in.
	waiting := make(chan struct{})

	var entered sync.Once

	vr.views.mu.Lock()
	vr.views.holdAbort = hold
	vr.views.readEntered = func(consumed int) {
		if consumed == 8 {
			entered.Do(func() { close(waiting) })
		}
	}
	vr.views.mu.Unlock()

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	engine := vr.engineEnd(t)
	_ = engine.SetWriteDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a pipe takes its deadline

	got := make(chan []byte, 1)
	ended := make(chan error, 1)

	go func() {
		b, err := io.ReadAll(s)
		got <- b
		ended <- err
	}()

	if _, err := engine.Write(append([]byte{'f', 0, 0, 0, 7}, "abc"...)); err != nil {
		t.Fatalf("the frame's start: %v", err)
	}

	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the relay never read on into the frame's rest")
	}

	vr.srv.views.held.end("v1")

	// THE REST IS READ after the grant ended, the reset held back.
	if _, err := engine.Write([]byte("WXYZ")); err != nil {
		t.Fatalf("the frame's rest: %v", err)
	}

	release.Do(func() { close(hold) })

	select {
	case err := <-ended:
		if b := <-got; bytes.ContainsAny(b, "WXYZ") {
			t.Errorf("the viewer read %q, past its grant's end", b)
		}

		if code := websocket.CloseCode(err); code != websocket.CloseAuthorisationEnded {
			t.Errorf("the view closed with %d (%v), want %d", code, err, websocket.CloseAuthorisationEnded)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view never ended")
	}
}

// AN INPUT VIEW WHOSE WRITE TO THE ENGINE FAILS ENDS AS A RELAY LOST, the failure
// recorded before the view ends, whichever side saw it first.
func TestAnInputViewWhoseWriteFailsSaysTheRelayWasLost(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	vr.engineEnd(t)

	vr.views.mu.Lock()
	vr.views.writeErr = errors.New("the relay was lost")
	vr.views.mu.Unlock()

	if _, err := s.Write([]byte{'k', 0, 0, 0, 1, 'a'}); err != nil {
		t.Fatalf("write: %v", err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if code := websocket.CloseCode(err); code != websocket.CloseRelayLost {
			t.Errorf("the view closed with %d (%v), want %d", code, err, websocket.CloseRelayLost)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view never ended")
	}
}

// A VIEW WHOSE OPEN TOOK PAST THE ADMISSION'S BOUND IS NOT UPGRADED, however its open
// answered, and the stream it opened is reset.
func TestAViewOpenedPastItsAdmissionsBoundAdmitsNone(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.admitWait = 200 * time.Millisecond
	vr.views.during = func() { time.Sleep(600 * time.Millisecond) }

	if _, err := vr.open(t, viewToken); err == nil {
		t.Fatal("a view opened past its admission's bound was upgraded")
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted == 1 })

	if got := vr.views.marks(); got != 0 {
		t.Errorf("a view the edge refused after its admission recorded %d opens", got)
	}
}

// A VIEW'S OPEN IS RECORDED ONCE ITS VIEWER IS UPGRADED (#1028), and one whose open
// could not be recorded is ended as a relay lost, which its viewer connects again after,
// its stream reset.
func TestAViewsOpenIsRecordedOnceUpgradedOrItEnds(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	waitFor(t, func() bool { return vr.views.marks() == 1 })

	_ = s.Close()

	// A RECORD REFUSED ENDS THE VIEW AS WHAT REFUSED IT: its token's end and its session's
	// stop as themselves, so the viewer does not connect again, and anything else as a
	// relay lost, which it does.
	for markErr, want := range map[error]int{
		errors.New("the ledger did not answer"): websocket.CloseRelayLost,
		ErrViewEnded:                            websocket.CloseAuthorisationEnded,
		ErrViewMoved:                            websocket.CloseMoved,
	} {
		failed := newViewRig(t, false)
		failed.views.markErr = markErr

		s, err := failed.open(t, viewToken)
		if err != nil {
			t.Fatalf("open: %v", err)
		}

		done := make(chan error, 1)

		go func() {
			_, err := io.ReadAll(s)
			done <- err
		}()

		select {
		case err := <-done:
			if code := websocket.CloseCode(err); code != want {
				t.Errorf("a view whose record answered %v closed with %d (%v), want %d", markErr, code, err, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("a view whose record answered %v was never ended", markErr)
		}

		waitFor(t, func() bool { _, _, aborted, _ := failed.views.counts(); return aborted == 1 })

		if got := failed.views.marks(); got != 1 {
			t.Errorf("the open was asked to be recorded %d times", got)
		}
	}
}

// A VIEW WHOSE SESSION STOPPED AS ITS OPEN WAS RECORDED SAYS SO, though the ledger answers
// its token ended: a session's end takes its views' tokens with it.
func TestAViewWhoseSessionStoppedAsItOpenedSaysSo(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.views.markErr = ErrViewEnded
	vr.views.markHook = vr.views.stop

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if code := websocket.CloseCode(err); code != websocket.CloseMoved {
			t.Errorf("a view whose session stopped as it opened closed with %d (%v), want %d", code, err,
				websocket.CloseMoved)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view was never ended")
	}
}

// A VIEW WHOSE OPEN COULD NOT BE RECORDED IS ENDED AS WHAT ENDED AROUND IT, whatever the
// ledger answered: the edge stopping, its grant ending, or its session stopping as the
// open was recorded.
func TestAViewWhoseRecordFailedSaysWhatEndedAroundIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		turn func(vr *viewRig, stop context.CancelFunc)
		want int
	}{
		"the edge stopping":    {func(_ *viewRig, stop context.CancelFunc) { stop() }, websocket.CloseGoingAway},
		"its grant ended":      {func(vr *viewRig, _ context.CancelFunc) { vr.srv.views.held.end("v1") }, websocket.CloseAuthorisationEnded},
		"its session stopping": {func(vr *viewRig, _ context.CancelFunc) { vr.views.stop() }, websocket.CloseMoved},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base, stop := context.WithCancel(t.Context())
			t.Cleanup(stop)

			vr := newViewRigIn(t, base, false)
			vr.views.life, vr.views.stop = context.WithCancel(base)
			vr.views.markErr = errors.New("the ledger did not answer")
			vr.views.markHook = func() { c.turn(vr, stop) }

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			done := make(chan error, 1)

			go func() {
				_, err := io.ReadAll(s)
				done <- err
			}()

			select {
			case err := <-done:
				// GOING AWAY READS AS THE STREAM'S CLEAN END to a client's stream.
				if code := websocket.CloseCode(err); code != c.want && (c.want != websocket.CloseGoingAway || err != nil) {
					t.Errorf("closed with %d (%v), want %d", code, err, c.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the view was never ended")
			}
		})
	}
}
