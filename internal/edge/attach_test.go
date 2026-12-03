package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// fakeAttach is an attach source over one guest end: the terminal it opens is a pipe whose
// far end the test reads and writes as the guest would, bound to a life the test may end.
type fakeAttach struct {
	mu      sync.Mutex
	refused *api.Refusal
	recheck *api.Refusal
	hang    chan struct{}
	// endAtOpen ends the terminal's binding as it is handed over; onRecheck, when set,
	// runs as a recheck is asked.
	endAtOpen bool
	onRecheck func()
	// onOpen, when set, runs as a terminal opens.
	onOpen func()
	// lostAfterExit, when set, opens a terminal whose relay refuses the client's input as
	// lost, and gives up the guest's Exit it already holds only once release is closed.
	lostAfterExit bool
	release       chan struct{}
	// shared opens each terminal as a collaborator's (#1322).
	shared  bool
	opened  int
	ended   int
	aborted int
	guest   net.Conn
	life    context.Context
	move    context.CancelFunc
}

func (f *fakeAttach) Open(context.Context, *webauth.Grant, string) (*Attachment, *api.Refusal) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.refused != nil {
		return nil, f.refused
	}

	f.opened++

	if f.onOpen != nil {
		f.onOpen()
	}

	if f.lostAfterExit {
		lost := &lostAfterExit{release: f.release, closed: make(chan struct{})}

		return &Attachment{Stream: lost, Life: context.Background(), End: func() {}, Abort: func() { _ = lost.Close() }}, nil
	}

	near, far := net.Pipe()
	f.guest = far

	life, move := context.WithCancel(context.Background())
	f.life, f.move = life, move

	if f.endAtOpen {
		move()
	}

	return &Attachment{Stream: near, Life: life, Shared: f.shared, End: func() {
		f.mu.Lock()
		defer f.mu.Unlock()

		f.ended++
		move()
	}, Abort: func() {
		f.mu.Lock()
		f.aborted++
		f.mu.Unlock()

		_ = near.Close()
	}}, nil
}

// abortedCount is how many terminals were aborted rather than closed.
func (f *fakeAttach) abortedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.aborted
}

func (f *fakeAttach) Recheck(context.Context, *webauth.Grant, string) *api.Refusal {
	f.mu.Lock()
	hang := f.hang
	refused := f.recheck
	onRecheck := f.onRecheck
	f.mu.Unlock()

	if onRecheck != nil {
		onRecheck()
	}

	// A RECHECK THAT NEVER ANSWERS, whatever its context says, until the test lets it go.
	if hang != nil {
		<-hang
	}

	return refused
}

// theGuest is the far end of the terminal opened last.
func (f *fakeAttach) theGuest() net.Conn {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.guest
}

func (f *fakeAttach) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.opened, f.ended
}

// attachRig is the edge with attach over a fake source, served over a real socket, and a
// signed-in owner.
type attachRig struct {
	*rig

	source *fakeAttach
	server *httptest.Server
	stop   context.CancelFunc
	owner  signedIn
}

func newAttachRig(t *testing.T, recheck time.Duration) *attachRig {
	t.Helper()

	r := newRig(t, nil)
	ar := &attachRig{rig: r, source: &fakeAttach{}}

	base, stop := context.WithCancel(t.Context())
	ar.stop = stop

	srv, err := New(base, Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: recheck, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		Attach: ar.source})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()
	ar.owner = r.signIn()

	ar.server = httptest.NewServer(r.h)
	t.Cleanup(ar.server.Close)

	return ar
}

// dial attaches as the owner, with edit's changes to the upgrade.
func (ar *attachRig) dial(edit func(http.Header)) (*websocket.Stream, *http.Response, error) {
	header := http.Header{}
	header.Set("Cookie", "__Host-billet-session="+ar.owner.session)

	if edit != nil {
		edit(header)
	}

	// A DEADLINE OF ITS OWN, so a handler that waits on a source the test holds fails
	// here rather than holding the test until its cleanup lets the source go.
	ctx, cancel := context.WithTimeout(ar.t.Context(), 30*time.Second)
	ar.t.Cleanup(cancel)

	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(ar.server.URL, "http")+"/api/v1/workspaces/"+
		aWorkspace+"/attach", AttachProtocol, header, ar.server.Client())
}

// attachRefusal is what a refused upgrade answered: its status and the API's error code.
func attachRefusal(t *testing.T, resp *http.Response) (int, string) {
	t.Helper()

	if resp == nil {
		t.Fatal("a refusal answered nothing")
	}
	defer func() { _ = resp.Body.Close() }()

	var body api.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("a refusal's body is not the API's error: %v", err)
	}

	return resp.StatusCode, body.Error.Code
}

// EVERYTHING THAT CAN REFUSE AN ATTACH DOES SO BEFORE THE UPGRADE, as the API's error, and
// opens nothing: another origin, an upgrade without the subprotocol, no session, the
// owner's or every owner's attaches at their bound, and the source's own refusal.
func TestAnAttachIsRefusedBeforeItIsUpgraded(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		header  func(http.Header)
		prepare func(ar *attachRig)
		status  int
		code    string
	}{
		"another origin": {header: func(h http.Header) { h.Set("Origin", "https://elsewhere.example") },
			status: http.StatusForbidden, code: api.CodeForbidden},
		"no session": {header: func(h http.Header) { h.Del("Cookie") }, status: http.StatusUnauthorized},
		"the owner's attaches": {prepare: func(ar *attachRig) {
			ar.srv.attaches.mu.Lock()
			ar.srv.attaches.byOwner["github/1001"] = attachPerOwner
			ar.srv.attaches.mu.Unlock()
		}, status: http.StatusTooManyRequests, code: api.CodeUnavailable},
		"every attach": {prepare: func(ar *attachRig) {
			for range attachAll {
				ar.srv.attaches.slots <- struct{}{}
			}
		}, status: http.StatusServiceUnavailable, code: api.CodeUnavailable},
		"the source's refusal": {prepare: func(ar *attachRig) {
			ar.source.refused = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
				Message: "the workspace is not running"}
		}, status: http.StatusConflict, code: api.CodeConflict},
		"a binding that ended as the terminal opened": {prepare: func(ar *attachRig) {
			ar.source.endAtOpen = true
		}, status: http.StatusConflict, code: api.CodeConflict},
		"a binding that ended, and a ledger that could not tell": {prepare: func(ar *attachRig) {
			ar.source.endAtOpen = true
			ar.source.recheck = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
				Message: "the ledger could not be read"}
		}, status: http.StatusServiceUnavailable, code: api.CodeUnavailable},
		"a binding that ended, and a source that never answers": {prepare: func(ar *attachRig) {
			hang := make(chan struct{})
			ar.t.Cleanup(func() { close(hang) })

			ar.source.endAtOpen = true
			ar.source.hang = hang
			ar.srv.attaches.recheckWait = 100 * time.Millisecond
		}, status: http.StatusServiceUnavailable, code: api.CodeUnavailable},
		"a binding that ended, and a grant that ended meanwhile": {prepare: func(ar *attachRig) {
			ar.source.endAtOpen = true
			ar.source.onRecheck = func() { ar.srv.drop(ar.store.only().ID) }
		}, status: http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ar := newAttachRig(t, 5*time.Minute)
			if tc.prepare != nil {
				tc.prepare(ar)
			}

			_, resp, err := ar.dial(tc.header) //nolint:bodyclose // attachRefusal closes a refusal's body
			if err == nil {
				t.Fatalf("%s: the attach was upgraded", name)
			}

			status, code := attachRefusal(t, resp)
			if status != tc.status || (tc.code != "" && code != tc.code) {
				t.Errorf("%s: refused %d %q, want %d %q", name, status, code, tc.status, tc.code)
			}

			opened, _ := ar.source.counts()

			switch {
			case strings.HasPrefix(name, "a binding"):
				// OPENED, AND ABORTED AT THE HANDOVER.
				if opened != 1 || ar.source.abortedCount() != 1 {
					t.Errorf("%s: %d terminals opened, %d aborted, want one of each", name, opened,
						ar.source.abortedCount())
				}
			case opened != 0 && name != "the source's refusal":
				t.Errorf("%s: a terminal was opened for a refused attach", name)
			}
		})
	}

	// AN UPGRADE WITHOUT THE SUBPROTOCOL is refused as a request this route does not serve.
	ar := newAttachRig(t, 5*time.Minute)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ar.server.URL+"/api/v1/workspaces/"+aWorkspace+
		"/attach", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	ar.owner.send(req)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Protocol", "something.else")

	resp, err := ar.server.Client().Do(req) //nolint:bodyclose // attachRefusal closes it
	if err != nil {
		t.Fatal(err)
	}

	if status, code := attachRefusal(t, resp); status != http.StatusBadRequest || code != api.CodeBadRequest {
		t.Errorf("an upgrade offering another subprotocol answered %d %q", status, code)
	}

	if opened, _ := ar.source.counts(); opened != 0 {
		t.Error("a terminal was opened for an upgrade offering another subprotocol")
	}
}

// AN ATTACH CARRIES ONE FRAME A MESSAGE, a whole frame of the largest size included, in
// both directions.
func TestAnAttachCarriesOneFrameAMessage(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	guest := ar.source.theGuest()

	// THE CLIENT'S FRAME reaches the guest as it was sent.
	go func() { _ = relay.WriteFrame(stream, relay.KindData, []byte("whoami\n")) }() //nolint:errcheck // what the guest reads is what is judged

	f, err := relay.ReadFrame(guest)
	if err != nil || f.Kind != relay.KindData || string(f.Payload) != "whoami\n" {
		t.Fatalf("the guest read %+v, %v", f, err)
	}

	// THE GUEST'S LARGEST FRAME reaches the client whole.
	big := bytes.Repeat([]byte("x"), relay.MaxFrame)
	go func() { _ = relay.WriteFrame(guest, relay.KindData, big) }() //nolint:errcheck // what the client reads is what is judged

	f, err = relay.ReadFrame(stream)
	if err != nil || f.Kind != relay.KindData || !bytes.Equal(f.Payload, big) {
		t.Fatalf("the client read a frame of %d bytes, %v, want %d", len(f.Payload), err, len(big))
	}
}

// AN ATTACH ENDS WITH THE CODE THAT SAYS WHY (ADR-040): the shell's exit, the
// authorisation's end, the workspace moving, the edge stopping, the relay ending, and a
// message that is not one frame a client sends; and whatever ends it, its terminal and
// its binding are let go.
func TestAnAttachEndsWithTheCodeThatSaysWhy(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		recheck time.Duration
		// wait is how long a recheck may take, attachRecheckWait when zero.
		wait time.Duration
		end  func(ar *attachRig, stream *websocket.Stream)
		code int
	}{
		"the shell exited": {end: func(ar *attachRig, _ *websocket.Stream) {
			_ = relay.WriteFrame(ar.source.theGuest(), relay.KindExit, []byte{0, 0, 0, 0}) //nolint:errcheck // the close the client reads is what is judged
		}, code: websocket.CloseNormal},
		"the session was revoked": {end: func(ar *attachRig, _ *websocket.Stream) {
			ar.srv.drop(ar.store.only().ID)
		}, code: websocket.CloseAuthorisationEnded},
		"the owner is refused at a recheck": {recheck: 20 * time.Millisecond, end: func(ar *attachRig, _ *websocket.Stream) {
			ar.source.mu.Lock()
			ar.source.recheck = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden}
			ar.source.mu.Unlock()
		}, code: websocket.CloseAuthorisationEnded},
		"a recheck finds it not running": {recheck: 20 * time.Millisecond, end: func(ar *attachRig, _ *websocket.Stream) {
			ar.source.mu.Lock()
			ar.source.recheck = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict}
			ar.source.mu.Unlock()
		}, code: websocket.CloseMoved},
		"a recheck that never answers": {recheck: 20 * time.Millisecond, wait: 100 * time.Millisecond, end: func(ar *attachRig, _ *websocket.Stream) {
			hang := make(chan struct{})
			ar.t.Cleanup(func() { close(hang) })

			ar.source.mu.Lock()
			ar.source.hang = hang
			ar.source.mu.Unlock()
		}, code: websocket.CloseAuthorisationEnded},
		"the session ended in the ledger": {recheck: 20 * time.Millisecond, end: func(ar *attachRig, _ *websocket.Stream) {
			if _, err := ar.store.End(ar.t.Context(), ar.store.only().ID, EndRevoked, "a test"); err != nil {
				ar.t.Fatal(err)
			}
		}, code: websocket.CloseAuthorisationEnded},
		"a window's size that is not one": {end: func(_ *attachRig, stream *websocket.Stream) {
			_ = relay.WriteFrame(stream, relay.KindResize, []byte{0, 1}) //nolint:errcheck // the close the client reads is what is judged
		}, code: websocket.CloseUnsupported},
		"the workspace moved": {end: func(ar *attachRig, _ *websocket.Stream) {
			ar.source.mu.Lock()
			move := ar.source.move
			ar.source.mu.Unlock()
			move()
		}, code: websocket.CloseMoved},
		"the edge is stopping": {end: func(ar *attachRig, _ *websocket.Stream) { ar.stop() },
			code: websocket.CloseGoingAway},
		"the relay ended": {end: func(ar *attachRig, _ *websocket.Stream) { _ = ar.source.theGuest().Close() },
			code: websocket.CloseRelayLost},
		"a message that is no frame": {end: func(_ *attachRig, stream *websocket.Stream) {
			_, _ = stream.Write([]byte("not a frame")) //nolint:errcheck // the close the client reads is what is judged
		}, code: websocket.CloseUnsupported},
		"an exit sent by the client": {end: func(_ *attachRig, stream *websocket.Stream) {
			_ = relay.WriteFrame(stream, relay.KindExit, []byte{0, 0, 0, 0}) //nolint:errcheck // the close the client reads is what is judged
		}, code: websocket.CloseUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			recheck := tc.recheck
			if recheck == 0 {
				recheck = 5 * time.Minute
			}

			ar := newAttachRig(t, recheck)
			if tc.wait != 0 {
				ar.srv.attaches.recheckWait = tc.wait
			}

			stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
			if err != nil {
				t.Fatalf("attach: %v", err)
			}
			defer func() { _ = stream.Close() }()

			// THE GUEST DRAINS what the client sends, as a shell would.
			go func() { _, _ = io.Copy(io.Discard, ar.source.theGuest()) }() //nolint:errcheck // the guest drains until its end closes

			tc.end(ar, stream)

			type ending struct {
				err    error
				exited bool
			}

			closed := make(chan ending, 1)

			go func() {
				exited := false

				for {
					f, err := relay.ReadFrame(stream)
					if err != nil {
						closed <- ending{err: err, exited: exited}

						return
					}

					exited = exited || f.Kind == relay.KindExit
				}
			}()

			select {
			case got := <-closed:
				// A NORMAL CLOSE AND A GOING-AWAY ARE THE STREAM'S END to the client's reader
				// (the library's), told apart by the guest's Exit, which only the first follows;
				// every other close carries its code. attachClose's own order is held below.
				if tc.code == websocket.CloseNormal || tc.code == websocket.CloseGoingAway {
					if want := tc.code == websocket.CloseNormal; !errors.Is(got.err, io.EOF) || got.exited != want {
						t.Errorf("%s: ended with %v having read an exit %t, want a clean end and an exit %t", name,
							got.err, got.exited, want)
					}

					break
				}

				if code := websocket.CloseCode(got.err); code != tc.code {
					t.Errorf("%s: closed with %d (%v), want %d", name, code, got.err, tc.code)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: the attach went on", name)
			}

			// ABORTED FOR EVERY CAUSE BUT THE SHELL'S EXIT, so no input queued at the node reaches
			// a guest whose terminal ended for its authority or its compute.
			wantAborted := 1
			if tc.code == websocket.CloseNormal {
				wantAborted = 0
			}

			if aborted := ar.source.abortedCount(); aborted != wantAborted {
				t.Errorf("%s: the terminal was aborted %d times, want %d: once for any cause but the exit", name,
					aborted, wantAborted)
			}

			// LET GO, ONCE: the binding ended, and the guest's end of the terminal reads its close.
			deadline := time.Now().Add(10 * time.Second)

			for {
				if _, ended := ar.source.counts(); ended == 1 {
					break
				}

				if time.Now().After(deadline) {
					t.Fatalf("%s: the attach's binding was never let go", name)
				}

				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// A STREAM'S CAUSE IS ASKED IN ADR-040'S ORDER: the shell's exit first, a client gone,
// the edge stopping before the grant (which a stopping edge ends too), the grant, the
// binding, a message that is no frame, and the relay last.
func TestAnAttachsCauseIsAskedInOrder(t *testing.T) {
	t.Parallel()

	ended, end := context.WithCancel(t.Context())
	end()

	for name, tc := range map[string]*struct {
		stopped, revoked, moved bool
		cause                   attachEnd
		code                    int
	}{
		"exited, whatever else": {stopped: true, revoked: true, moved: true, cause: attachEnd{exited: true}, code: websocket.CloseNormal},
		"the client gone":       {revoked: true, cause: attachEnd{clientGone: true}, code: 0},
		"stopping, grant ended": {stopped: true, revoked: true, moved: true, code: websocket.CloseGoingAway},
		"revoked, moved":        {revoked: true, moved: true, code: websocket.CloseAuthorisationEnded},
		"a recheck refused":     {moved: true, cause: attachEnd{authEnded: true}, code: websocket.CloseAuthorisationEnded},
		"moved, no frame":       {moved: true, cause: attachEnd{notFrame: true}, code: websocket.CloseMoved},
		"no frame":              {cause: attachEnd{notFrame: true}, code: websocket.CloseUnsupported},
		"nothing but the relay": {code: websocket.CloseRelayLost},
	} {
		base := t.Context()
		if tc.stopped {
			base = ended
		}

		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat"},
			webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
		if tc.revoked {
			g.End()
		}

		life := t.Context()
		if tc.moved {
			life = ended
		}

		s := &Server{base: base}

		if code, _ := s.attachClose(g, &Attachment{Life: life}, &tc.cause); code != tc.code {
			t.Errorf("%s: closed with %d, want %d", name, code, tc.code)
		}
	}
}

// A TERMINAL OUTLIVES THE EDGE'S OWN READ AND WRITE BOUNDS, which a hijacked connection
// would otherwise keep: both ends are still heard after them.
func TestAnAttachOutlivesTheEdgesBounds(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)

	// THE EDGE'S BOUNDS, short: a request's whole read and write.
	ar.server.Close()
	bounded := httptest.NewUnstartedServer(ar.h)
	bounded.Config.ReadTimeout = 200 * time.Millisecond
	bounded.Config.WriteTimeout = 200 * time.Millisecond
	bounded.Start()
	t.Cleanup(bounded.Close)
	ar.server = bounded

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	guest := ar.source.theGuest()

	// PAST BOTH BOUNDS, by the wall clock the server's deadlines are set on.
	time.Sleep(500 * time.Millisecond)

	go func() { _ = relay.WriteFrame(stream, relay.KindData, []byte("late\n")) }() //nolint:errcheck // what the guest reads is what is judged

	if f, err := relay.ReadFrame(guest); err != nil || string(f.Payload) != "late\n" {
		t.Fatalf("after the edge's bounds the guest read %q, %v", f.Payload, err)
	}

	go func() { _ = relay.WriteFrame(guest, relay.KindData, []byte("still here\n")) }() //nolint:errcheck // what the client reads is what is judged

	if f, err := relay.ReadFrame(stream); err != nil || string(f.Payload) != "still here\n" {
		t.Fatalf("after the edge's bounds the client read %q, %v", f.Payload, err)
	}
}

// THE GATE REFUSES BEFORE ANYTHING ABOUT THE CALLER IS READ: another origin, a HEAD, a
// handshake Accept would not take, and every person's terminals at their bound each answer
// without a session being read, with or without one.
func TestAnAttachsGateReadsNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit    func(*http.Request)
		prepare func(ar *attachRig)
		status  int
	}{
		"another origin, no session": {edit: func(r *http.Request) {
			r.Header.Del("Cookie")
			r.Header.Set("Origin", "https://elsewhere.example")
		}, status: http.StatusForbidden},
		"a HEAD":          {edit: func(r *http.Request) { r.Method = http.MethodHead }, status: http.StatusMethodNotAllowed},
		"another version": {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "8") }, status: http.StatusBadRequest},
		"every person's terminals": {prepare: func(ar *attachRig) {
			for range attachAll {
				ar.srv.attaches.slots <- struct{}{}
			}
		}, status: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ar := newAttachRig(t, 5*time.Minute)
			if tc.prepare != nil {
				tc.prepare(ar)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ar.server.URL+"/api/v1/workspaces/"+
				aWorkspace+"/attach", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}

			ar.owner.send(req)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			req.Header.Set("Sec-WebSocket-Protocol", AttachProtocol)

			if tc.edit != nil {
				tc.edit(req)
			}

			reads := ar.store.reads()

			resp, err := ar.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			if resp.StatusCode != tc.status || ar.store.reads() != reads {
				t.Errorf("%s: answered %d having read the session %d times, want %d and none", name, resp.StatusCode,
					ar.store.reads()-reads, tc.status)
			}

			if opened, _ := ar.source.counts(); opened != 0 {
				t.Errorf("%s: a terminal was opened", name)
			}
		})
	}
}

// AN ATTACH GIVES ITS PLACES BACK WHEN IT ENDS, the person's and every person's.
func TestAnAttachGivesBackItsPlaces(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	_ = stream.Close()

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ar.srv.attaches.mu.Lock()
		held := len(ar.srv.attaches.byOwner)
		ar.srv.attaches.mu.Unlock()

		if held == 0 && len(ar.srv.attaches.slots) == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("an ended attach kept its places: %d people, %d slots", held, len(ar.srv.attaches.slots))
		}
	}
}

// A PERSON'S TERMINALS ARE COUNTED BY THEIR GITHUB ID, which a rename does not change.
func TestAPersonsTerminalsAreCountedByTheirID(t *testing.T) {
	t.Parallel()

	s := &Server{attaches: attaches{byOwner: map[string]int{}, slots: make(chan struct{}, attachAll),
		recheckWait: attachRecheckWait}}
	grant := func(login string) *webauth.Grant {
		return webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: login, SubjectID: "1001"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
	}

	for i := range attachPerOwner {
		login := "octocat"
		if i%2 == 1 {
			login = "renamed"
		}

		if _, ok := s.takeAttach(grant(login)); !ok {
			t.Fatalf("terminal %d of the person's %d was refused", i, attachPerOwner)
		}
	}

	if _, ok := s.takeAttach(grant("renamed-again")); ok {
		t.Error("a renamed person held more terminals than they may")
	}
}

// lostAfterExit is a relay that ended after the guest's Exit reached it: the client's
// input is refused as lost, and the Exit is read only once release is closed.
type lostAfterExit struct {
	release chan struct{}
	closed  chan struct{}
	once    sync.Once
	mu      sync.Mutex
	exit    *bytes.Reader
}

func (l *lostAfterExit) Write([]byte) (int, error) {
	return 0, errors.New("the relay was reset as lost")
}

func (l *lostAfterExit) Read(p []byte) (int, error) {
	select {
	case <-l.release:
	case <-l.closed:
		return 0, errors.New("the relay was reset as lost")
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.exit == nil {
		var exit bytes.Buffer
		if err := relay.WriteFrame(&exit, relay.KindExit, []byte{0, 0, 0, 7}); err != nil {
			return 0, err
		}

		l.exit = bytes.NewReader(exit.Bytes())
	}

	if l.exit.Len() == 0 {
		return 0, errors.New("the relay was reset as lost")
	}

	return l.exit.Read(p)
}

func (l *lostAfterExit) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

// A SHELL'S EXIT HELD WHEN THE RELAY ENDS IS STILL DELIVERED, and the stream closed as an
// exit: the client's input saw the relay's end first, the closer chose a relay lost, and
// only then does the guest's reader reach the Exit.
func TestAnExitHeldWhenTheRelayEndsIsDelivered(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)
	release := make(chan struct{})
	ar.source.lostAfterExit, ar.source.release = true, release

	var drained sync.Once

	ar.srv.attaches.onDrain = func(<-chan struct{}) { drained.Do(func() { close(release) }) }

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if err := relay.WriteFrame(stream, relay.KindData, []byte("ls\n")); err != nil {
		t.Fatalf("the client's input: %v", err)
	}

	type ending struct {
		status []byte
		err    error
	}

	ended := make(chan ending, 1)

	go func() {
		var status []byte

		for {
			f, err := relay.ReadFrame(stream)
			if err != nil {
				ended <- ending{status: status, err: err}

				return
			}

			if f.Kind == relay.KindExit {
				status = f.Payload
			}
		}
	}()

	select {
	case got := <-ended:
		if !bytes.Equal(got.status, []byte{0, 0, 0, 7}) || !errors.Is(got.err, io.EOF) {
			t.Errorf("the client read the exit %v and an end %v (close %d), want status 7 and a clean end",
				got.status, got.err, websocket.CloseCode(got.err))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the stream never ended")
	}
}

// A REVOCATION WHILE A LOST RELAY DRAINS ENDS THE DRAIN, AND NOTHING THE GUEST SENDS AFTER
// IT IS FORWARDED. The close's own bound is an hour here. With the guest silent, only the
// revocation can end the wait; with its Exit released after the revocation, the closer is
// held until the guest's reader has decided, which must be to forward nothing.
func TestARevocationCutsALostRelaysDrainShort(t *testing.T) {
	t.Parallel()

	for name, releaseExit := range map[string]bool{"a silent guest": false, "an exit after it": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ar := newAttachRig(t, 5*time.Minute)
			release := make(chan struct{})
			ar.source.lostAfterExit, ar.source.release = true, release
			ar.srv.attaches.closeWait = time.Hour

			var revoked sync.Once

			ar.srv.attaches.onDrain = func(guestDone <-chan struct{}) {
				revoked.Do(func() {
					ar.srv.drop(ar.store.only().ID)

					if !releaseExit {
						return
					}

					close(release)

					select {
					case <-guestDone:
					case <-time.After(10 * time.Second):
					}
				})
			}

			stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
			if err != nil {
				t.Fatalf("attach: %v", err)
			}
			defer func() { _ = stream.Close() }()

			if err := relay.WriteFrame(stream, relay.KindData, []byte("ls\n")); err != nil {
				t.Fatalf("the client's input: %v", err)
			}

			type ending struct {
				exited bool
				err    error
			}

			ended := make(chan ending, 1)

			go func() {
				exited := false

				for {
					f, err := relay.ReadFrame(stream)
					if err != nil {
						ended <- ending{exited: exited, err: err}

						return
					}

					exited = exited || f.Kind == relay.KindExit
				}
			}()

			select {
			case got := <-ended:
				if code := websocket.CloseCode(got.err); code != websocket.CloseAuthorisationEnded || got.exited {
					t.Errorf("a drain cut short by a revocation closed %d (%v) having forwarded an exit %t, "+
						"want 4401 and nothing after the revocation", code, got.err, got.exited)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("a revocation did not end a lost relay's drain")
			}
		})
	}
}

// A LOST RELAY WHOSE OWNER STILL STANDS CLOSES AS A RELAY LOST, its rechecks answered
// within the authority's life rather than the relay's, which has ended: a recheck asked in
// the relay's life would read as could-not-tell and end the authorisation.
func TestALostRelaysRechecksAnswerInTheAuthoritysLife(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 20*time.Millisecond)
	ar.source.lostAfterExit, ar.source.release = true, make(chan struct{})
	ar.srv.attaches.closeWait = 500 * time.Millisecond

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if err := relay.WriteFrame(stream, relay.KindData, []byte("ls\n")); err != nil {
		t.Fatalf("the client's input: %v", err)
	}

	ended := make(chan error, 1)

	go func() {
		for {
			if _, err := relay.ReadFrame(stream); err != nil {
				ended <- err

				return
			}
		}
	}()

	select {
	case err := <-ended:
		if code := websocket.CloseCode(err); code != websocket.CloseRelayLost {
			t.Errorf("a lost relay whose owner stands closed %d (%v), want 4502", code, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stream never ended")
	}
}

// A RECHECK THAT REFUSES WHILE A LOST RELAY DRAINS IS STILL HEARD: the relay's end does not
// end the rechecks, and a refusal ends the drain (whose own bound is an hour here) and
// closes the stream 4401.
func TestARefusalWhileALostRelayDrainsIsHeard(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 20*time.Millisecond)
	ar.source.lostAfterExit, ar.source.release = true, make(chan struct{})
	ar.srv.attaches.closeWait = time.Hour

	ar.srv.attaches.onDrain = func(<-chan struct{}) {
		ar.source.mu.Lock()
		ar.source.recheck = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden}
		ar.source.mu.Unlock()
	}

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if err := relay.WriteFrame(stream, relay.KindData, []byte("ls\n")); err != nil {
		t.Fatalf("the client's input: %v", err)
	}

	ended := make(chan error, 1)

	go func() {
		for {
			if _, err := relay.ReadFrame(stream); err != nil {
				ended <- err

				return
			}
		}
	}()

	select {
	case err := <-ended:
		if code := websocket.CloseCode(err); code != websocket.CloseAuthorisationEnded {
			t.Errorf("a refusal during a lost relay's drain closed %d (%v), want 4401", code, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a refusal during a lost relay's drain was never heard")
	}
}

// A TERMINAL ENDS WITH THE PROXY'S TOKEN ITS REQUEST CAME THROUGH, as an authorisation's
// end: the request's context ends at the token's expiry with errProxyTokenOver, as
// authenticated sets it, and the client reads 4401, never a relay lost it would join again.
func TestATerminalEndsWithItsProxysToken(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)

	// THE REQUEST'S DEADLINE AS A PROXY'S TOKEN SETS IT, a moment after the terminal opens.
	ar.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithDeadlineCause(r.Context(), time.Now().Add(300*time.Millisecond), errProxyTokenOver)
		defer cancel()

		ar.h.ServeHTTP(w, r.WithContext(ctx))
	})

	stream, _, err := ar.dial(nil) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	go func() { _, _ = io.Copy(io.Discard, ar.source.theGuest()) }() //nolint:errcheck // the guest drains until its end closes

	ended := make(chan error, 1)

	go func() {
		for {
			if _, err := relay.ReadFrame(stream); err != nil {
				ended <- err

				return
			}
		}
	}()

	select {
	case err := <-ended:
		if code := websocket.CloseCode(err); code != websocket.CloseAuthorisationEnded {
			t.Errorf("a terminal whose proxy token expired closed %d (%v), want 4401", code, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a terminal outlived its proxy's token")
	}
}

// A PROXY'S TOKEN THAT EXPIRES WHILE THE TERMINAL OPENS REFUSES IT BEFORE THE UPGRADE: the
// session's grant goes on, but the request's authorisation ended, so the handover answers
// 401 and the stream opened for it is aborted.
func TestAProxysTokenThatExpiresAsATerminalOpensRefusesIt(t *testing.T) {
	t.Parallel()

	ar := newAttachRig(t, 5*time.Minute)

	expire := make(chan context.CancelCauseFunc, 1)

	ar.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)

		expire <- cancel

		ar.h.ServeHTTP(w, r.WithContext(ctx))
	})

	ar.source.mu.Lock()
	ar.source.onOpen = func() { (<-expire)(errProxyTokenOver) }
	ar.source.mu.Unlock()

	_, resp, err := ar.dial(nil) //nolint:bodyclose // attachRefusal closes a refusal's body
	if err == nil {
		t.Fatal("a terminal whose proxy token expired as it opened was upgraded")
	}

	if status, _ := attachRefusal(t, resp); status != http.StatusUnauthorized {
		t.Errorf("a terminal whose proxy token expired as it opened was refused %d, want 401", status)
	}

	if opened, _ := ar.source.counts(); opened != 1 || ar.source.abortedCount() != 1 {
		t.Errorf("%d terminals opened, %d aborted, want one of each", opened, ar.source.abortedCount())
	}
}

// A COLLABORATOR'S TERMINAL HOLDS TWO OF EVERY PERSON'S PLACES WHILE IT IS OPEN, AND AN
// OWNER'S ONE (#1322); with one place left, an owner attaches and a collaborator is refused
// with 503, their terminal aborted.
func TestACollaboratorsTerminalHoldsTwoPlaces(t *testing.T) {
	t.Parallel()

	for _, shared := range []bool{false, true} {
		ar := newAttachRig(t, time.Hour)
		ar.source.shared = shared

		stream, resp, err := ar.dial(nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		if err != nil {
			t.Fatalf("shared %t: the attach: %v", shared, err)
		}

		want := 1
		if shared {
			want = 2
		}

		// THE PLACES ARE COUNTED BEFORE THE UPGRADE, so the dial's answer follows them.
		if got := len(ar.srv.attaches.slots); got != want {
			t.Errorf("shared %t: an open terminal holds %d places, want %d", shared, got, want)
		}

		// BOTH COME BACK when the terminal ends; the deadline only bounds a failure.
		_ = stream.Close()

		deadline := time.Now().Add(10 * time.Second)
		for len(ar.srv.attaches.slots) != 0 && time.Now().Before(deadline) {
			runtime.Gosched()
		}

		if got := len(ar.srv.attaches.slots); got != 0 {
			t.Errorf("shared %t: an ended terminal still holds %d places", shared, got)
		}
	}

	for _, shared := range []bool{false, true} {
		ar := newAttachRig(t, time.Hour)
		ar.source.shared = shared

		for range attachAll - 1 {
			ar.srv.attaches.slots <- struct{}{}
		}

		stream, resp, err := ar.dial(nil)
		if resp != nil && resp.Body != nil && !shared {
			_ = resp.Body.Close()
		}

		switch {
		case !shared && err != nil:
			t.Errorf("an owner's attach with one place left: %v", err)
		case shared && err == nil:
			t.Error("a collaborator's attach with one place left was upgraded")
		case shared:
			if status, _ := attachRefusal(t, resp); status != http.StatusServiceUnavailable ||
				ar.source.abortedCount() != 1 {
				t.Errorf("a collaborator's attach with one place left: %d, aborted %d", status,
					ar.source.abortedCount())
			}
		}

		if stream != nil {
			_ = stream.Close()
		}
	}
}

// A TERMINAL ON A SHARE IS ASKED AGAIN AT LEAST EVERY FIVE MINUTES, whatever the deployment's
// recheck; an owner's terminal keeps the deployment's.
func TestATerminalOnAShareIsAskedAgainAtLeastEveryFiveMinutes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		recheck time.Duration
		shared  bool
		want    time.Duration
	}{
		{12 * time.Hour, true, 5 * time.Minute},
		{12 * time.Hour, false, 12 * time.Hour},
		{time.Minute, true, time.Minute},
	} {
		if got := attachRecheckEvery(tc.recheck, tc.shared); got != tc.want {
			t.Errorf("a recheck of %s, shared %t, is every %s, want %s", tc.recheck, tc.shared, got, tc.want)
		}
	}
}
