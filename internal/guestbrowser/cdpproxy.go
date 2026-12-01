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

// The proxy's bounds.
const (
	cdpHeaderBound = 10 * time.Second
	cdpHeaderBytes = 16 << 10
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
			http.Error(w, "only a WebSocket upgrade is served", http.StatusMethodNotAllowed)

			return
		}

		if _, ok := r.Header["Origin"]; ok {
			http.Error(w, "a request with an Origin is refused", http.StatusForbidden)

			return
		}

		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "only a WebSocket upgrade is served", http.StatusBadRequest)

			return
		}

		ep, ok := src()
		if accepted, bound := launchOf(r); !ok || (bound && accepted != ep.launch) {
			http.Error(w, "no browser is running", http.StatusServiceUnavailable)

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
			http.Error(w, "not found", http.StatusNotFound)

			return
		}

		host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

		proxy := &httputil.ReverseProxy{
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
				http.Error(w, "the browser did not answer", http.StatusBadGateway)
			},
		}

		proxy.ServeHTTP(w, r)
	})
}

// serveCDP proxies CDP on l until ctx ends, and closes l when it returns. A WebSocket
// already proxied ends with its browser or its client.
func serveCDP(ctx context.Context, l net.Listener, src devtools, _ *slog.Logger) error {
	srv := &http.Server{
		Handler:           cdpHandler(src),
		ReadHeaderTimeout: cdpHeaderBound,
		MaxHeaderBytes:    cdpHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return ctx },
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

	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) || ctx.Err() != nil {
		return nil
	}

	return err
}

// validBrowserPath says p is a browser target's path as DevToolsActivePort names it.
func validBrowserPath(p string) bool { return browserPath.MatchString(p) }
