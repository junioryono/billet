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
	mu     sync.Mutex
	guest  net.Conn
	life   context.Context
	stop   context.CancelFunc
	opened int
	ended  int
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

	return &CDPStream{Stream: near, Life: f.life, End: func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}}, nil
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
// connection and the status line the edge answered, when it answered one itself.
func (cr *cdpRig) dial(t *testing.T, id string, headers ...string) (net.Conn, *bufio.Reader) {
	t.Helper()

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", strings.TrimPrefix(cr.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	req := "GET /api/v1/browser/sessions/" + id + "/cdp HTTP/1.1\r\nHost: billet.example.com\r\n" +
		strings.Join(headers, "\r\n") + "\r\n\r\n"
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

	// THE ENGINE'S ANSWER, AND A FRAME AFTER IT, reach the client as written.
	answer := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n\x81\x02hi"
	go func() {
		if _, err := io.WriteString(guest, answer); err != nil {
			t.Errorf("the guest could not answer: %v", err)
		}
	}()

	got := make([]byte, len(answer))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != answer {
		t.Fatalf("the client read %q (%v), want the engine's answer", got, err)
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
			conn, _ := cr.dial(t, "s1", cdpHandshake...)

			guest := cr.waitGuest(t)
			if _, err := http.ReadRequest(bufio.NewReader(guest)); err != nil {
				t.Fatalf("the guest read no handshake: %v", err)
			}

			end(cr)

			// BOTH ENDS CLOSED: the guest's reads end, and so do the client's, each with a
			// close and not with the guard's own deadline.
			if err := guest.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := guest.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the guest's end is still open: %v", err)
			}

			if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the client's connection is still open: %v", err)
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
	} {
		_, br := cr.dial(t, tc.id, tc.headers...)
		if status := statusOf(t, br); !strings.Contains(status, " "+tc.want+" ") {
			t.Errorf("%s: answered %q, want %s", name, status, tc.want)
		}
	}

	cr.cdp.mu.Lock()
	defer cr.cdp.mu.Unlock()

	if cr.cdp.opened != 0 {
		t.Errorf("%d streams were opened for refused requests", cr.cdp.opened)
	}
}
