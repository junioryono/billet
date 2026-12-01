package guestbrowser

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CDP REACHES CHROME THROUGH THE ENGINE, AND ONLY AS A WEBSOCKET. Chrome serves DevTools
// on a port bound to the guest's loopback (a connection to it from any other address
// was refused, measured 2026-12-01), and the engine proxies CDPPort to it: the
// browser's endpoint at /devtools/browser and a page's at /devtools/page/<id>, as a
// WebSocket upgrade and nothing else. Chrome's /json routes are not served: their
// answers name the loopback port, which means nothing to whoever is on the other end
// of the relay. A request carrying an Origin is refused, as a browser page's would be
// (Chrome refuses one too unless told otherwise, and the engine never tells it), and
// Host is rewritten to the loopback address Chrome requires (it answered a foreign Host
// with a 500, measured).

// endpoint is a running browser's DevTools endpoint: its loopback port, the browser
// target's path, and the launch it belongs to.
type endpoint struct {
	port   int
	path   string
	launch string
}

// devtools is the running browser's endpoint, or ok false when none runs.
type devtools func() (endpoint, bool)

// A CONNECTION IS ONE LAUNCH'S. It carries one request, never kept alive for another,
// and that request reaches the browser that was running when the connection was
// accepted or none: a client connected to one launch never finds itself talking to the
// next.
type connLaunch struct{}

// The proxy's bounds: a request's header, and the connections it holds at once,
// handshakes and WebSockets together.
const (
	cdpHeaderBound = 10 * time.Second
	cdpHeaderBytes = 16 << 10
	maxCDPConns    = 32
)

var (
	browserPath = regexp.MustCompile(`^/devtools/browser/[0-9a-f-]{36}$`)
	pagePath    = regexp.MustCompile(`^/devtools/page/[0-9A-F]{32}$`)
)

// cdpHandler is the proxy's one handler.
func cdpHandler(src devtools) http.Handler {
	launchOf := func(r *http.Request) (string, bool) {
		l, ok := r.Context().Value(connLaunch{}).(string)

		return l, ok
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			refuse(w, "only a WebSocket upgrade is served", http.StatusMethodNotAllowed)

			return
		}

		if _, ok := r.Header["Origin"]; ok {
			refuse(w, "a request with an Origin is refused", http.StatusForbidden)

			return
		}

		// THE WHOLE HANDSHAKE, AND NOTHING ELSE: without Connection's upgrade token the
		// proxy would pass an ordinary request on to Chrome, and a body is no part of one.
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !headerHasToken(r.Header, "Connection", "upgrade") ||
			r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			refuse(w, "only a WebSocket upgrade is served", http.StatusBadRequest)

			return
		}

		ep, ok := src()
		if accepted, bound := launchOf(r); !ok || (bound && accepted != ep.launch) {
			refuse(w, "no browser is running", http.StatusServiceUnavailable)

			return
		}

		port, browser := ep.port, ep.path

		target := ""

		switch {
		case r.URL.Path == "/devtools/browser", r.URL.Path == browser:
			target = browser
		case pagePath.MatchString(r.URL.Path):
			target = r.URL.Path
		default:
			refuse(w, "not found", http.StatusNotFound)

			return
		}

		host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

		proxy := &httputil.ReverseProxy{
			Transport: chromeTransport,
			// ONLY THE UPGRADE IS CARRIED: any other answer's body could stall for as long
			// as Chrome holds it, and with it the slot.
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode != http.StatusSwitchingProtocols {
					_ = resp.Body.Close()

					return errNotUpgraded
				}

				return nil
			},
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme = "http"
				pr.Out.URL.Host = host
				pr.Out.URL.Path = target
				pr.Out.URL.RawPath = ""
				pr.Out.URL.RawQuery = ""
				pr.Out.Host = host
				pr.Out.Header.Del("Origin")
			},
			ErrorLog: log.New(io.Discard, "", 0),
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				refuse(w, "the browser did not answer", http.StatusBadGateway)
			},
		}

		proxy.ServeHTTP(w, r)
	})
}

// cdpConnLimit is how many connections the proxy holds at once: maxCDPConns, but in the
// test that needs every slot held. A variable for its test alone.
var cdpConnLimit = maxCDPConns

// cdpRequestBound is how long a request may take to arrive, from its first byte to its
// handler's hijack: longer than the dial and Chrome's answer it waits on, or a
// slow Chrome would cancel an upgrade. A variable for its test alone.
var cdpRequestBound = 3 * cdpHeaderBound

// serveCDP proxies CDP on l until ctx ends, and closes l when it returns. A WebSocket
// already proxied ends with its browser or its client.
func serveCDP(ctx context.Context, l net.Listener, src devtools, _ *slog.Logger) error {
	srv := &http.Server{
		Handler:           cdpHandler(src),
		ReadHeaderTimeout: cdpHeaderBound,
		// THE WHOLE REQUEST IS BOUNDED, its body too, which Go reads on its own for a
		// request it answers itself (an Expect it does not know): a slot is never held by
		// a client that stalls there. A hijacked upgrade's deadline is cleared by Go.
		ReadTimeout:    cdpRequestBound,
		MaxHeaderBytes: cdpHeaderBytes,
		ErrorLog:       log.New(io.Discard, "", 0),
		BaseContext:    func(net.Listener) context.Context { return ctx },
		// OPTIONS * TOO REACHES THE PROXY'S HANDLER, which refuses it with a bound on what
		// is left of it: Go's own answer to it reads a body with none.
		DisableGeneralOptionsHandler: true,
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			ep, ok := src()
			if !ok {
				ep.launch = ""
			}

			return context.WithValue(ctx, connLaunch{}, ep.launch)
		},
	}

	srv.SetKeepAlivesEnabled(false)

	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()

	err := srv.Serve(&limitListener{Listener: l, slots: make(chan struct{}, cdpConnLimit)})
	if errors.Is(err, http.ErrServerClosed) || ctx.Err() != nil {
		return nil
	}

	return err
}

// chromeTransport reaches Chrome's loopback endpoint with its handshake bounded: a
// Chrome that accepts and never answers would otherwise hold a slot for good. A
// WebSocket once upgraded runs for as long as its session.
var chromeTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: cdpHeaderBound}).DialContext,
	ResponseHeaderTimeout: cdpHeaderBound,
	DisableKeepAlives:     true,
	Proxy:                 nil,
}

// errNotUpgraded is Chrome's answer to a handshake that was not the upgrade.
var errNotUpgraded = errors.New("guestbrowser: Chrome did not upgrade the connection")

// refuse answers a request the proxy will not carry, with a bound on reading what is
// left of it: a body the server drains as it ends the request would otherwise hold the
// connection, and its slot, for as long as the client stalls it.
func refuse(w http.ResponseWriter, msg string, code int) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(cdpHeaderBound)) //nolint:errcheck // the connection closes regardless

	http.Error(w, msg, code)
}

// headerHasToken says one of h's name fields lists token, as a comma-separated list
// compared without case.
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}

	return false
}

// limitListener closes a connection past its slots at once, before anything is spent on
// it; a connection's slot comes back when it is closed.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}

		select {
		case l.slots <- struct{}{}:
			return &slotConn{Conn: c, free: func() { <-l.slots }}, nil
		default:
			_ = c.Close()
		}
	}
}

// slotConn gives its slot back once, when it is closed.
type slotConn struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *slotConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.free)

	return err
}

// Write gives up on a client that does not read within clientWriteBound: an upgraded
// connection copies Chrome's output to its client until one end ends, and a client that
// stopped reading would otherwise hold its slot past its browser, which Go's server
// never closes once hijacked.
func (c *slotConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(clientWriteBound)); err != nil {
		return 0, err
	}

	return c.Conn.Write(p)
}

// clientWriteBound is how long one write to a client may wait for it to read. A variable for
// its test alone.
var clientWriteBound = 3 * cdpHeaderBound

// validBrowserPath says p is a browser target's path as DevToolsActivePort names it.
func validBrowserPath(p string) bool { return browserPath.MatchString(p) }
