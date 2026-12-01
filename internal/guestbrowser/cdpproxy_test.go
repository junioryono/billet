package guestbrowser

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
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

	src := func() (int, string, bool) { return 0, "", false }
	if f != nil {
		port := f.port(t)
		src = func() (int, string, bool) { return port, testBrowserPath, true }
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
		"a page's Origin":         {upgrade("/devtools/browser", "Origin: https://evil.example\r\n"), http.StatusForbidden},
		"an empty Origin":         {upgrade("/devtools/browser", "Origin: \r\n"), http.StatusForbidden},
		"a POST":                  {strings.Replace(upgrade("/devtools/browser", ""), "GET", "POST", 1), http.StatusMethodNotAllowed},
		"no upgrade":              {"GET /devtools/browser HTTP/1.1\r\nHost: x\r\n\r\n", http.StatusBadRequest},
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
