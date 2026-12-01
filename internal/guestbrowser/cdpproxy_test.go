package guestbrowser

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testBrowserPath = "/devtools/browser/294a507a-4842-4196-9536-7c06ad20d1dc"

// fakeDevTools is Chrome's DevTools endpoint as the proxy reaches it: it records what
// arrived and, on an upgrade, echoes what it is sent.
type fakeDevTools struct {
	mu      sync.Mutex
	hosts   []string
	paths   []string
	origins []string
	server  *httptest.Server
}

func newFakeDevTools(t *testing.T) *fakeDevTools {
	t.Helper()

	f := &fakeDevTools{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hosts = append(f.hosts, r.Host)
		f.paths = append(f.paths, r.URL.Path)
		f.origins = append(f.origins, r.Header.Get("Origin"))
		f.mu.Unlock()

		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
			return
		}

		if rw.Flush() != nil {
			return
		}

		buf := make([]byte, 64)

		n, err := rw.Read(buf)
		if err != nil {
			return
		}

		if _, err := conn.Write(buf[:n]); err != nil {
			t.Errorf("the fake could not echo: %v", err)
		}
	}))

	t.Cleanup(f.server.Close)

	return f
}

func (f *fakeDevTools) port(t *testing.T) int {
	t.Helper()

	_, p, err := net.SplitHostPort(f.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// proxyFor serves cdpHandler in front of f, or of no browser when f is nil.
func proxyFor(t *testing.T, f *fakeDevTools) string {
	t.Helper()

	src := func() (endpoint, bool) { return endpoint{}, false }
	if f != nil {
		port := f.port(t)
		src = func() (endpoint, bool) { return endpoint{port: port, path: testBrowserPath, launch: testLaunch}, true }
	}

	proxy := httptest.NewServer(cdpHandler(src))
	t.Cleanup(proxy.Close)

	return proxy.Listener.Addr().String()
}

// request sends raw to addr and answers the status code and the connection, open.
func request(t *testing.T, addr, raw string) (int, *bufio.Reader, net.Conn) {
	t.Helper()

	conn := dial(t, addr)

	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}

	// AN UPGRADE'S BODY IS EMPTY: what follows is the stream, read from br.
	if resp.StatusCode != http.StatusSwitchingProtocols {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
	}

	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, br, conn
}

func upgrade(path, extra string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: edge.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" + extra + "\r\n"
}

// A WEBSOCKET REACHES CHROME'S LOOPBACK ENDPOINT, Host rewritten to the address Chrome
// requires, the browser's path supplied, and its bytes carried both ways.
func TestAWebSocketIsProxiedToChromesLoopbackEndpoint(t *testing.T) {
	t.Parallel()

	f := newFakeDevTools(t)
	addr := proxyFor(t, f)

	for _, path := range []string{"/devtools/browser", testBrowserPath, "/devtools/page/0123456789ABCDEF0123456789ABCDEF"} {
		code, br, conn := request(t, addr, upgrade(path, ""))
		if code != http.StatusSwitchingProtocols {
			t.Fatalf("%s: %d, want 101", path, code)
		}

		if _, err := io.WriteString(conn, "ping"); err != nil {
			t.Fatal(err)
		}

		echo := make([]byte, 4)
		if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "ping" {
			t.Errorf("%s: echoed %q, %v", path, echo, err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	want := []string{testBrowserPath, testBrowserPath, "/devtools/page/0123456789ABCDEF0123456789ABCDEF"}
	if strings.Join(f.paths, ",") != strings.Join(want, ",") {
		t.Errorf("Chrome was asked for %v, want %v", f.paths, want)
	}

	for _, h := range f.hosts {
		if h != "127.0.0.1:"+strconv.Itoa(f.port(t)) {
			t.Errorf("Chrome was sent Host %q", h)
		}
	}
}

// NOTHING BUT A WEBSOCKET UPGRADE OF A DEVTOOLS PATH, WITHOUT AN ORIGIN, IS PROXIED.
func TestTheProxyRefusesEverythingElse(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		raw  string
		want int
	}{
		"a page's Origin": {upgrade("/devtools/browser", "Origin: https://evil.example\r\n"), http.StatusForbidden},
		"an empty Origin": {upgrade("/devtools/browser", "Origin: \r\n"), http.StatusForbidden},
		"a POST":          {strings.Replace(upgrade("/devtools/browser", ""), "GET", "POST", 1), http.StatusMethodNotAllowed},
		"no upgrade":      {"GET /devtools/browser HTTP/1.1\r\nHost: x\r\n\r\n", http.StatusBadRequest},
		"an upgrade without its connection": {strings.Replace(upgrade("/devtools/browser", ""), "Connection: Upgrade\r\n", "", 1),
			http.StatusBadRequest},
		"an upgrade with a body": {strings.Replace(upgrade("/devtools/browser", "Content-Length: 4\r\n"), "\r\n\r\n", "\r\n\r\nbody", 1),
			http.StatusBadRequest},
		"the json routes":         {upgrade("/json/version", ""), http.StatusNotFound},
		"another browser":         {upgrade("/devtools/browser/00000000-0000-0000-0000-000000000000", ""), http.StatusNotFound},
		"a page of another shape": {upgrade("/devtools/page/../browser", ""), http.StatusNotFound},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A CHROME OF THE CASE'S OWN, so its never being reached is the case's to say.
			f := newFakeDevTools(t)

			if code, _, _ := request(t, proxyFor(t, f), c.raw); code != c.want {
				t.Errorf("%d, want %d", code, c.want)
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			if len(f.paths) != 0 {
				t.Errorf("Chrome was reached by %v", f.paths)
			}
		})
	}

	if code, _, _ := request(t, proxyFor(t, nil), upgrade("/devtools/browser", "")); code != http.StatusServiceUnavailable {
		t.Errorf("with no browser: %d, want 503", code)
	}
}

// A CONNECTION IS ONE LAUNCH'S: one accepted while a launch ran never reaches the next,
// one accepted with none running reaches no later one, and none carries a second
// request.
func TestAProxiedConnectionIsBoundToItsLaunch(t *testing.T) {
	t.Parallel()

	f := newFakeDevTools(t)
	port := f.port(t)

	var (
		mu     sync.Mutex
		launch = testLaunch
		up     = true
	)

	src := func() (endpoint, bool) {
		mu.Lock()
		defer mu.Unlock()

		return endpoint{port: port, path: testBrowserPath, launch: launch}, up
	}

	l := listen(t)

	go func() { _ = serveCDP(t.Context(), l, src, quiet()) }() //nolint:errcheck // ends with the test

	set := func(l string, running bool) {
		mu.Lock()
		launch, up = l, running
		mu.Unlock()
	}

	send := func(conn net.Conn) int {
		if _, err := io.WriteString(conn, upgrade("/devtools/browser", "")); err != nil {
			t.Fatal(err)
		}

		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no answer: %v", err)
		}

		_ = resp.Body.Close()

		return resp.StatusCode
	}

	// ACCEPTED UNDER ONE LAUNCH, ASKED UNDER THE NEXT.
	early := dial(t, l.Addr().String())
	syncAccepted(t, f, l)
	set(strings.Repeat("e", 32), true)

	if code := send(early); code != http.StatusServiceUnavailable {
		t.Errorf("a connection of the last launch reached the next: %d, want 503", code)
	}

	// ACCEPTED WITH NONE RUNNING, ASKED ONCE ONE RUNS.
	set("", false)

	idle := dial(t, l.Addr().String())
	syncAccepted(t, f, l)
	set(testLaunch, true)

	if code := send(idle); code != http.StatusServiceUnavailable {
		t.Errorf("a connection made while nothing ran reached a later launch: %d, want 503", code)
	}

	// ONE REQUEST A CONNECTION: a refused one is closed after its answer.
	refused := dial(t, l.Addr().String())

	if _, err := io.WriteString(refused, upgrade("/json/version", "")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(refused)

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.Copy(io.Discard, resp.Body) //nolint:errcheck // the answer's status is what is read
	_ = resp.Body.Close()

	if err := refused.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("a refused connection was kept for another request: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.paths) != 0 {
		t.Errorf("Chrome was reached by %v", f.paths)
	}
}

// syncAccepted waits until the proxy has accepted the connection just dialled, by a
// request of its own that the proxy answers only once it has accepted every connection
// before it, in order.
func syncAccepted(t *testing.T, _ *fakeDevTools, l net.Listener) {
	t.Helper()

	probe := dial(t, l.Addr().String())
	defer probe.Close()

	if _, err := io.WriteString(probe, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(probe), nil)
	if err != nil {
		t.Fatalf("the proxy did not answer: %v", err)
	}

	_ = resp.Body.Close()
}

// THE PROXY HOLDS AT MOST maxCDPConns CONNECTIONS: one past them is closed at once,
// before the header bound would close it.
func TestTheProxyHoldsABoundedNumberOfConnections(t *testing.T) {
	t.Parallel()

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- serveCDP(ctx, l, func() (endpoint, bool) { return endpoint{}, false }, quiet()) }()

	defer func() {
		cancel()
		<-served
	}()

	// HELD OPEN BY THE TEST, each closed at its end by dial.
	for range maxCDPConns {
		dial(t, l.Addr().String())
	}

	// EACH HELD SAYS NOTHING, so each keeps its slot until the header bound; the proxy
	// accepts in order, so the next is past them all.
	past := dial(t, l.Addr().String())

	if err := past.SetReadDeadline(time.Now().Add(cdpHeaderBound / 2)); err != nil {
		t.Fatal(err)
	}

	if _, err := past.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("a connection past the bound read %v, want it closed at once", err)
	}
}

// A REFUSED REQUEST WHOSE BODY STALLS DOES NOT HOLD ITS CONNECTION: it is read for no
// longer than the header bound, and closed.
func TestARefusedRequestWithAStalledBodyIsClosed(t *testing.T) {
	t.Parallel()

	addr := proxyFor(t, nil)
	conn := dial(t, addr)

	if _, err := io.WriteString(conn, "POST /devtools/browser HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc"); err != nil {
		t.Fatal(err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(3 * cdpHeaderBound)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Errorf("a refused request whose body stalled was held: %v", err)
	}
}

// A HANDSHAKE CHROME ANSWERS WITH ANYTHING BUT THE UPGRADE IS NOT CARRIED, so an answer
// whose body stalls holds no slot: the client is told the browser did not answer.
func TestAnAnswerThatIsNotTheUpgradeIsNotCarried(t *testing.T) {
	t.Parallel()

	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })

	chrome := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		// THE BODY STALLS until the test ends or the proxy hangs up.
		select {
		case <-stall:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(chrome.Close)

	_, portText, err := net.SplitHostPort(chrome.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	proxy := httptest.NewServer(cdpHandler(func() (endpoint, bool) {
		return endpoint{port: port, path: testBrowserPath, launch: testLaunch}, true
	}))
	t.Cleanup(proxy.Close)

	conn := dial(t, proxy.Listener.Addr().String())
	if err := conn.SetReadDeadline(time.Now().Add(cdpHeaderBound)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(conn, upgrade("/devtools/browser", "")); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer while Chrome stalled its body: %v", err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("the proxy answered %d, want 502", resp.StatusCode)
	}
}

// OPTIONS * REACHES THE PROXY'S OWN HANDLER, which refuses it as it refuses every request
// but the upgrade, never Go's, which would read its body without a bound.
func TestOptionsReachesTheProxysOwnHandler(t *testing.T) {
	t.Parallel()

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- serveCDP(ctx, l, func() (endpoint, bool) { return endpoint{}, false }, quiet()) }()

	defer func() {
		cancel()
		<-served
	}()

	if code, _, _ := request(t, l.Addr().String(), "OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n"); code != http.StatusMethodNotAllowed {
		t.Errorf("OPTIONS * was answered %d, want the proxy's own 405", code)
	}
}

// A REQUEST GO ANSWERS ITSELF (an Expect it does not know) READS ITS BODY UNDER THE
// PROXY'S BOUND: a client that stalls there loses its connection, never holds its slot.
func TestARequestThatStallsInItsBodyIsEnded(t *testing.T) {
	defer func(was time.Duration) { cdpRequestBound = was }(cdpRequestBound)

	cdpRequestBound = 300 * time.Millisecond

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- serveCDP(ctx, l, func() (endpoint, bool) { return endpoint{}, false }, quiet()) }()

	defer func() {
		cancel()
		<-served
	}()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), l.Addr().Network(), l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, "GET /json/version HTTP/1.1\r\nHost: x\r\nExpect: later\r\nContent-Length: 100\r\n\r\nsome"); err != nil {
		t.Fatal(err)
	}

	// THE CONNECTION ENDS within the bound, whatever was answered on it first.
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Errorf("the stalled request's connection was held: %v", err)
	}
}

// A CLIENT THAT STOPS READING IS GIVEN UP ON, AND ITS SLOT GIVEN BACK: behind a real
// upgrade through serveCDP, with Chrome's side writing without end, the proxy's write to
// it ends within the bound and the proxy closes the connection itself. With the proxy
// holding one connection, the stalled client's, another is admitted only once that slot
// is back, while the stalled client never closes its end. Not parallel, as it shortens
// the bound and the limit.
func TestAClientThatStopsReadingIsGivenUpOn(t *testing.T) {
	defer func(was time.Duration, limit int) { clientWriteBound, cdpConnLimit = was, limit }(clientWriteBound, cdpConnLimit)

	clientWriteBound, cdpConnLimit = 300*time.Millisecond, 1

	release, stop := make(chan struct{}), make(chan struct{})

	var handlers sync.WaitGroup

	// THE BACKEND ENDS WITH THE TEST, whatever the test did: a handler waiting to be
	// released is stopped, and joined.
	t.Cleanup(func() {
		close(stop)
		handlers.Wait()
	})

	flood := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handlers.Add(1)
		defer handlers.Done()

		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
			return
		}

		if rw.Flush() != nil {
			return
		}

		// QUIET UNTIL RELEASED, so the upgraded connection lives and holds its slot.
		select {
		case <-release:
		case <-stop:
			return
		}

		chunk := make([]byte, 64<<10)

		for {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer flood.Close()

	_, port, err := net.SplitHostPort(flood.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() {
		served <- serveCDP(ctx, l, func() (endpoint, bool) {
			return endpoint{port: n, path: testBrowserPath, launch: testLaunch}, true
		}, quiet())
	}()

	defer func() {
		cancel()
		<-served
	}()

	code, _, conn := request(t, l.Addr().String(), upgrade("/devtools/browser", ""))
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade was answered %d", code)
	}

	// THE STALLED CLIENT HOLDS ITS END OPEN, reading nothing, to the test's end.
	defer conn.Close()

	// probe answers whether another connection was admitted, and an error only when it was
	// neither admitted nor closed by the proxy: a deadline is a connection held unanswered.
	probe := func() (bool, error) {
		other, err := (&net.Dialer{}).DialContext(t.Context(), l.Addr().Network(), l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()

		if err := other.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}

		if _, err := io.WriteString(other, "GET /json/version HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
				return false, nil
			}

			return false, err
		}

		resp, err := http.ReadResponse(bufio.NewReader(other), nil)
		switch {
		case err == nil:
			_ = resp.Body.Close()

			return true, nil
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET):
			return false, nil
		default:
			return false, err
		}
	}

	// WHILE THE UPGRADE LIVES IT HOLDS THE ONE SLOT: another is closed at accept.
	switch admitted, err := probe(); {
	case err != nil:
		t.Fatalf("another connection was neither admitted nor closed: %v", err)
	case admitted:
		t.Fatal("another connection was admitted while the upgraded one held the only slot")
	}

	close(release)

	// ANOTHER IS ADMITTED ONLY ONCE THE STALLED CLIENT'S SLOT IS BACK.
	admitted := false

	for deadline := time.Now().Add(20 * time.Second); !admitted && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var err error

		if admitted, err = probe(); err != nil {
			t.Fatalf("another connection was neither admitted nor closed: %v", err)
		}
	}

	if !admitted {
		t.Error("the stalled client's slot was never given back: no other connection was admitted")
	}

	// AND THE PROXY ENDED THE STALLED CONNECTION: what was buffered drains to its end.
	if err := conn.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Errorf("the stalled connection was not ended by the proxy: %v", err)
	}
}
