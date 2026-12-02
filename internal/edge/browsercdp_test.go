package edge

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeCDP is a source whose one running session is "s1" of the tests' application, its
// stream one end of a pipe whose other end is the guest the test reads.
type fakeCDP struct {
	mu      sync.Mutex
	guest   net.Conn
	life    context.Context
	stop    context.CancelFunc
	opened  int
	ended   int
	aborted int
	closed  int
}

// closeCounted is a stream end whose ordinary closes the fake counts: an abort closes
// the pipe beneath it and is not one.
type closeCounted struct {
	net.Conn

	f *fakeCDP
}

func (c *closeCounted) Close() error {
	c.f.mu.Lock()
	c.f.closed++
	c.f.mu.Unlock()

	return c.Conn.Close()
}

// closes is how many of the fake's streams were closed as usual.
func (f *fakeCDP) closes() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.closed
}

func newFakeCDP() *fakeCDP {
	life, stop := context.WithCancel(context.Background())

	return &fakeCDP{life: life, stop: stop}
}

func (f *fakeCDP) OpenCDP(_ context.Context, g *webauth.Grant, id string) (*CDPStream, *api.Refusal) {
	if id != "s1" || g.Principal.ApplicationID != appID {
		return nil, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound, Message: "no such browser session"}
	}

	near, far := net.Pipe()

	f.mu.Lock()
	f.guest = far
	f.opened++
	f.mu.Unlock()

	return &CDPStream{Stream: &closeCounted{Conn: near, f: f}, Life: f.life, End: func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}, Abort: func() {
		f.mu.Lock()
		f.aborted++
		f.mu.Unlock()

		_ = near.Close()
	}}, nil
}

// counts are the streams the fake opened, ended and aborted.
func (f *fakeCDP) counts() (opened, ended, aborted int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.opened, f.ended, f.aborted
}

// cdpRig is an edge taking the tests' application's key, with a CDP route over cdp,
// served on a real listener: a CDP stream takes its connection whole.
type cdpRig struct {
	*keyRig
	cdp *fakeCDP
	url string
}

func newCDPRig(t *testing.T) *cdpRig {
	t.Helper()

	r := &keyRig{rig: newRig(t, nil), keys: newMemKeys()}
	cdp := newFakeCDP()
	t.Cleanup(cdp.stop)

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		Applications: &ApplicationOptions{Store: r.keys}, Browsers: cdp})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()
	r.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeBrowserSessions}})

	ts := httptest.NewServer(r.h)
	t.Cleanup(ts.Close)

	return &cdpRig{keyRig: r, cdp: cdp, url: ts.URL}
}

const cdpKey = "dGhlIHNhbXBsZSBub25jZQ=="

// dial sends a CDP handshake for session id with the headers given, and answers the
// connection and a reader of what the edge answered.
func (cr *cdpRig) dial(t *testing.T, id string, headers ...string) (net.Conn, *bufio.Reader) {
	t.Helper()

	return cr.dialRaw(t, "GET /api/v1/browser/sessions/"+id+"/cdp HTTP/1.1\r\nHost: billet.example.com\r\n"+
		strings.Join(headers, "\r\n")+"\r\n\r\n")
}

// dialRaw sends req as it is.
func (cr *cdpRig) dialRaw(t *testing.T, req string) (net.Conn, *bufio.Reader) {
	t.Helper()

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", strings.TrimPrefix(cr.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}

	return conn, bufio.NewReader(conn)
}

var cdpHandshake = []string{"Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: " + cdpKey,
	"Sec-WebSocket-Version: 13", "Authorization: Bearer " + appKey}

// statusOf reads the status line the edge answered with.
func statusOf(t *testing.T, br *bufio.Reader) string {
	t.Helper()

	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read the status: %v", err)
	}

	return strings.TrimSpace(line)
}

// A CDP STREAM CARRIES THE ENGINE'S HANDSHAKE AND EVERY BYTE AFTER, AND READS NONE: the
// guest is sent a handshake made from the client's key alone (no bearer key, no Origin,
// nothing else the client sent), and what either end writes reaches the other untouched.
func TestACDPStreamCarriesWhatItIsSentAndNothingElse(t *testing.T) {
	t.Parallel()

	cr := newCDPRig(t)
	conn, br := cr.dial(t, "s1", append(cdpHandshake, "X-Extra: secret")...)

	guest := cr.waitGuest(t)
	gr := bufio.NewReader(guest)

	req, err := http.ReadRequest(gr)
	if err != nil {
		t.Fatalf("the guest read no handshake: %v", err)
	}

	if req.URL.Path != "/devtools/browser" || req.Header.Get("Sec-WebSocket-Key") != cdpKey ||
		req.Header.Get("Authorization") != "" || req.Header.Get("X-Extra") != "" || req.Header.Get("Origin") != "" ||
		req.Header.Get("Sec-WebSocket-Version") != "13" || !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		t.Errorf("the guest was sent %s %v", req.URL.Path, req.Header)
	}

	// THE EDGE'S OWN ANSWER, once the engine's proved the upgrade, and the frame the engine
	// sent with its answer: nothing else of the engine's answer, its cookie above all.
	go func() {
		if _, err := io.WriteString(guest, anEngineAnswer+"Set-Cookie: s=guest\r\n\r\n\x81\x02hi"); err != nil {
			t.Errorf("the guest could not answer: %v", err)
		}
	}()

	want := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n\x81\x02hi"

	got := make([]byte, len(want))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != want {
		t.Fatalf("the client read %q (%v), want the edge's answer and the engine's frame", got, err)
	}

	// AND THE CLIENT'S FRAMES reach the guest as written.
	if _, err := conn.Write([]byte("\x81\x82abcd\x00\x00")); err != nil {
		t.Fatal(err)
	}

	frame := make([]byte, 8)
	if _, err := io.ReadFull(gr, frame); err != nil || string(frame) != "\x81\x82abcd\x00\x00" {
		t.Errorf("the guest read %q (%v)", frame, err)
	}
}

// anEngineAnswer is an engine's answer to the handshake of cdpKey, its headers unended.
const anEngineAnswer = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n"

// upgraded dials s1, answers the handshake as an engine, and reads the edge's 101: an
// established stream, its two ends.
func (cr *cdpRig) upgraded(t *testing.T) (client, guest net.Conn) {
	t.Helper()

	conn, br := cr.dial(t, "s1", cdpHandshake...)

	guest = cr.waitGuest(t)
	if _, err := http.ReadRequest(bufio.NewReader(guest)); err != nil {
		t.Fatalf("the guest read no handshake: %v", err)
	}

	go func() { _, _ = io.WriteString(guest, anEngineAnswer+"\r\n") }() //nolint:errcheck // the client's read says

	if status := statusOf(t, br); !strings.Contains(status, " 101 ") {
		t.Fatalf("the edge answered %q, want 101", status)
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read the edge's answer: %v", err)
		}

		if line == "\r\n" {
			return conn, guest
		}
	}
}

// waitGuest is the guest's end once the edge has opened the stream.
func (cr *cdpRig) waitGuest(t *testing.T) net.Conn {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		cr.cdp.mu.Lock()
		g := cr.cdp.guest
		cr.cdp.mu.Unlock()

		if g != nil {
			return g
		}

		if time.Now().After(deadline) {
			t.Fatal("the edge opened no stream")
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// A CDP STREAM ENDS WITH ITS KEY AND WITH ITS SESSION: a revoked key's grant ending, or
// the session no longer running, closes both ends.
func TestACDPStreamEndsWithItsKeyAndItsSession(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(*cdpRig){
		"the key revoked":     func(cr *cdpRig) { cr.srv.keys.end(keyID) },
		"the session stopped": func(cr *cdpRig) { cr.cdp.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := newCDPRig(t)
			conn, guest := cr.upgraded(t)

			// THE GUARDS' DEADLINES BEFORE THE END, so a prompt close cannot refuse them.
			if err := guest.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}

			end(cr)

			// BOTH ENDS CLOSED: the guest's reads end, and so do the client's, each with a
			// close and not with the guard's own deadline.
			if _, err := guest.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the guest's end is still open: %v", err)
			}
			if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the client's connection is still open: %v", err)
			}

			// ABORTED, NOT CLOSED: input the client queued reaches no browser after its
			// authority ended.
			waitFor(t, func() bool { _, ended, aborted := cr.cdp.counts(); return ended == 1 && aborted >= 1 })

			if closed := cr.cdp.closes(); closed != 0 {
				t.Errorf("a stream whose authority ended was closed as usual %d times", closed)
			}
		})
	}
}

// WHAT A CDP REQUEST MAY BE IS DECIDED BEFORE ANYTHING IS OPENED: anything but a GET, a
// request carrying an Origin, a handshake that is not a WebSocket's, no key, and another
// application's session are refused, and no stream is opened for any of them.
func TestACDPRequestIsRefusedBeforeAnythingIsOpened(t *testing.T) {
	t.Parallel()

	cr := newCDPRig(t)

	for name, tc := range map[string]struct {
		id      string
		headers []string
		want    string
	}{
		// THE EDGE'S OWN ORIGIN, so only the CDP route's own rule refuses it: no page's
		// script reaches a browser, even one the edge served.
		"an Origin": {"s1", append(cdpHandshake, "Origin: "+origin), "403"},
		// AND BEFORE ANY KEY IS READ: one with no key is refused for its Origin, not
		// challenged for a key.
		"an Origin and no key": {"s1", append(append([]string{}, cdpHandshake[:4]...), "Origin: "+origin), "403"},
		"no upgrade":           {"s1", []string{"Authorization: Bearer " + appKey}, "400"},
		"a short key": {"s1", []string{"Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: AAAA",
			"Sec-WebSocket-Version: 13", "Authorization: Bearer " + appKey}, "400"},
		"no key":            {"s1", cdpHandshake[:4], "401"},
		"another's session": {"s2", cdpHandshake, "404"},
		"two versions":      {"s1", append(cdpHandshake, "Sec-WebSocket-Version: 8"), "400"},
	} {
		_, br := cr.dial(t, tc.id, tc.headers...)
		if status := statusOf(t, br); !strings.Contains(status, " "+tc.want+" ") {
			t.Errorf("%s: answered %q, want %s", name, status, tc.want)
		}
	}

	// HTTP/1.0 is no WebSocket's.
	_, br := cr.dialRaw(t, "GET /api/v1/browser/sessions/s1/cdp HTTP/1.0\r\nHost: billet.example.com\r\n"+
		strings.Join(cdpHandshake, "\r\n")+"\r\n\r\n")
	if status := statusOf(t, br); !strings.Contains(status, " 400 ") {
		t.Errorf("HTTP/1.0: answered %q, want 400", status)
	}

	if opened, _, _ := cr.cdp.counts(); opened != 0 {
		t.Errorf("%d streams were opened for refused requests", opened)
	}
}

// AN ENGINE'S ANSWER THAT IS NOT THE UPGRADE IT WAS ASKED FOR REACHES NO CLIENT: each
// answer below is refused as it is read, long before the handshake's bound, and silence
// is refused at the bound; each answers 502, aborts the stream and gives back its place.
func TestAnEngineThatDoesNotUpgradeIsRefused(t *testing.T) {
	t.Parallel()

	const accept = "Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n"

	for name, answer := range map[string]string{
		"a wrong accept": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: AAAAAAAAAAAAAAAAAAAAAAAAAAA=\r\n\r\n",
		"a redirect": "HTTP/1.1 302 Found\r\nLocation: https://elsewhere.example\r\nSet-Cookie: s=guest\r\n" +
			"Content-Length: 0\r\n\r\n",
		// THE ACCEPT IT WAS ASKED FOR, on an answer that upgraded nothing.
		"a 200 carrying the accept": "HTTP/1.1 200 OK\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" + accept + "\r\n",
		"no connection upgrade":     "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n" + accept + "\r\n",
		"two accepts": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			accept + accept + "\r\n",
		"a body": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" + accept +
			"Content-Length: 5\r\n\r\nhello",
		"an extension it was not offered": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" + accept + "Sec-WebSocket-Extensions: permessage-deflate\r\n\r\n",
		"HTTP/1.0": "HTTP/1.0 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" + accept +
			"\r\n",
		// A REFUSAL'S BODY THAT STALLS, which the edge never waits for.
		"a refusal whose body stalls": "HTTP/1.1 404 Not Found\r\nContent-Length: 100\r\n\r\npartial",
		// THE KELVIN SIGN, which Unicode folds to a k and HTTP does not.
		"a token only Unicode folds": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websoc\u212aet\r\n" +
			"Connection: Upgrade\r\n" + accept + "\r\n",
		"a field name with a space": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" + accept + "Content Length: 5\r\n\r\n",
		"silence": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := newCDPRig(t)

			// THE BOUND IS SHORT ONLY FOR SILENCE; an answer must be refused as it is read.
			if answer == "" {
				cr.srv.cdps.wait = 200 * time.Millisecond
			}

			conn, br := cr.dial(t, "s1", cdpHandshake...)

			// A GUARD, well inside the 15 s bound, so an edge that waits for it fails.
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}

			guest := cr.waitGuest(t)
			if _, err := http.ReadRequest(bufio.NewReader(guest)); err != nil {
				t.Fatalf("the guest read no handshake: %v", err)
			}

			wrote := make(chan error, 1)

			if answer != "" {
				go func() {
					_, err := io.WriteString(guest, answer)
					wrote <- err
				}()
			}

			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read the edge's answer: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Set-Cookie") != "" ||
				resp.Header.Get("Location") != "" {
				t.Errorf("the edge answered %d %v, want its own 502", resp.StatusCode, resp.Header)
			}

			if answer != "" {
				if err := <-wrote; err != nil {
					t.Errorf("the edge did not read the guest's answer: %v", err)
				}
			}

			// GIVEN BACK ONCE THE HANDLER HAS FINISHED, which the places say.
			waitFor(t, func() bool {
				_, ended, aborted := cr.cdp.counts()

				cr.srv.cdps.mu.Lock()
				held := cr.srv.cdps.byApp[appID]
				cr.srv.cdps.mu.Unlock()

				return ended == 1 && aborted >= 1 && held == 0 && len(cr.srv.cdps.slots) == 0
			})
		})
	}
}

// THE GUEST'S OWN PROXY'S ANSWER IS AN UPGRADE: Go's reverse proxy writes Chrome's 101
// with Connection, the accept and Upgrade, in that order and that case (Go 1.26, measured
// 2026-12-01), and the client is answered with the edge's 101.
func TestTheGuestProxysAnswerIsAnUpgrade(t *testing.T) {
	t.Parallel()

	cr := newCDPRig(t)
	conn, br := cr.dial(t, "s1", cdpHandshake...)

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	guest := cr.waitGuest(t)
	if _, err := http.ReadRequest(bufio.NewReader(guest)); err != nil {
		t.Fatalf("the guest read no handshake: %v", err)
	}

	go func() {
		_, _ = io.WriteString(guest, "HTTP/1.1 101 WebSocket Protocol Handshake\r\nConnection: Upgrade\r\n"+ //nolint:errcheck // the client's read says
			"Sec-Websocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\nUpgrade: WebSocket\r\n\r\n")
	}()

	if status := statusOf(t, br); !strings.Contains(status, " 101 ") {
		t.Errorf("the guest proxy's answer was answered %q, want 101", status)
	}
}

// A CLIENT SPEAKS ONLY AFTER ITS UPGRADE IS ANSWERED: bytes it sent while the engine was
// asked are refused, and the guest is sent nothing past its handshake.
func TestAClientThatSpeaksBeforeItsUpgradeIsRefused(t *testing.T) {
	t.Parallel()

	cr := newCDPRig(t)
	conn, br := cr.dial(t, "s1", cdpHandshake...)

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	guest := cr.waitGuest(t)
	gr := bufio.NewReader(guest)

	if _, err := http.ReadRequest(gr); err != nil {
		t.Fatalf("the guest read no handshake: %v", err)
	}

	// SENT WHILE THE ENGINE IS ASKED, after the edge took the connection: on loopback a
	// write returns once the edge's socket holds it, so it is there before the answer.
	if _, err := io.WriteString(conn, "GET /smuggled HTTP/1.1\r\nHost: browser\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	sent := make(chan []byte, 1)

	go func() {
		if _, err := io.WriteString(guest, anEngineAnswer+"\r\n"); err != nil {
			sent <- nil

			return
		}

		b, _ := io.ReadAll(gr) //nolint:errcheck // what it read is the assertion; a pipe's end is EOF
		sent <- b
	}()

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read the edge's answer: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("a client that spoke before its upgrade was answered %s, want 502", resp.Status)
	}

	select {
	case b := <-sent:
		if len(b) != 0 {
			t.Errorf("the guest was sent %q past its handshake, want nothing", b)
		}
	case <-time.After(10 * time.Second):
		t.Error("the guest's stream never ended")
	}
}

// A STREAM THAT ENDS WITH ITS CLIENT IS CLOSED AS USUAL WHEN THE CLIENT CLOSED, and reset
// when the client's connection failed: only an end, never a failure, lets the node deliver
// what was queued.
func TestAStreamEndsAsItsClientEnded(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		reset bool
	}{"closed": {false}, "reset": {true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cr := newCDPRig(t)
			conn, _ := cr.upgraded(t)

			if tc.reset {
				tcp, ok := conn.(*net.TCPConn)
				if !ok {
					t.Fatalf("the client's connection is a %T", conn)
				}

				if err := tcp.SetLinger(0); err != nil {
					t.Fatal(err)
				}
			}

			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}

			waitFor(t, func() bool { _, ended, _ := cr.cdp.counts(); return ended == 1 })

			_, _, aborted := cr.cdp.counts()
			closed := cr.cdp.closes()

			switch {
			case tc.reset && (aborted == 0 || closed != 0):
				t.Errorf("a reset client's stream was aborted %d and closed %d times, want aborted alone", aborted, closed)
			case !tc.reset && (aborted != 0 || closed == 0):
				t.Errorf("a closed client's stream was aborted %d and closed %d times, want closed alone", aborted, closed)
			}
		})
	}
}

// NOTHING A CLIENT SENDS PAST ITS HANDSHAKE REACHES THE GUEST BEFORE THE UPGRADE: a
// request pipelined behind it is refused, and the guest is sent nothing.
func TestBytesPipelinedBehindAHandshakeAreRefused(t *testing.T) {
	t.Parallel()

	cr := newCDPRig(t)
	cr.srv.cdps.wait = 200 * time.Millisecond

	conn, br := cr.dialRaw(t, "GET /api/v1/browser/sessions/s1/cdp HTTP/1.1\r\nHost: billet.example.com\r\n"+
		strings.Join(cdpHandshake, "\r\n")+"\r\n\r\nGET /smuggled HTTP/1.1\r\nHost: browser\r\n\r\n")

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	guest := cr.waitGuest(t)

	// EVERYTHING THE GUEST IS SENT, read as it is sent, until its stream ends.
	sent := make(chan []byte, 1)

	go func() {
		b, _ := io.ReadAll(guest) //nolint:errcheck // what it read is the assertion; a pipe's end is EOF
		sent <- b
	}()

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read the edge's answer: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("a handshake with a request pipelined behind it answered %s, want 502", resp.Status)
	}

	select {
	case b := <-sent:
		if len(b) != 0 {
			t.Errorf("the guest was sent %q, want nothing", b)
		}
	case <-time.After(10 * time.Second):
		t.Error("the guest's stream never ended")
	}
}

// waitFor waits for cond, at most ten seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// A RELAY IS CLOSED AS USUAL ONLY FOR A CLEAN END WITH EVERY AUTHORITY STANDING: an
// authority that ended beside a clean end still resets it, so nothing queued at the node
// reaches the browser after its key, its session, its request or the edge ended.
func TestARelayIsClosedAsUsualOnlyWhileEveryAuthorityStands(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		clean                         bool
		request, grant, session, edge bool
		want                          bool
	}{
		"a clean end":                  {clean: true, want: true},
		"a failure":                    {},
		"a clean end, the key revoked": {clean: true, grant: true},
		"a clean end, the request":     {clean: true, request: true},
		"a clean end, the session":     {clean: true, session: true},
		"a clean end, the edge":        {clean: true, edge: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			req, endRequest := context.WithCancel(t.Context())
			defer endRequest()

			life, endLife := context.WithCancel(t.Context())
			defer endLife()

			g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication, ApplicationID: appID},
				webauth.Scope{}, time.Now().Add(time.Hour))

			if tc.request {
				endRequest()
			}

			if tc.grant {
				g.End()
			}

			if tc.session {
				endLife()
			}

			edge, stopEdge := context.WithCancel(t.Context())
			defer stopEdge()

			if tc.edge {
				stopEdge()
			}

			if got := closesAsUsual(edge, req, tc.clean, g, &CDPStream{Life: life}); got != tc.want {
				t.Errorf("closesAsUsual = %v, want %v", got, tc.want)
			}
		})
	}
}
