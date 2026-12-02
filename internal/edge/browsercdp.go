package edge

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// A BROWSER SESSION'S CDP OVER THE EDGE (#1022): an application's CDP client (Playwright's
// connectOverCDP, Puppeteer's connect) reaches its running session's browser as a
// WebSocket on the public origin, with one of the application's keys as a bearer token.
// The edge decides what the request may be before anything is opened, opens a relay
// stream to the session's guest engine, sends the engine a handshake of its own made
// from the client's key and version alone (so nothing else the client sent, its key
// above all, reaches the guest), and then carries bytes both ways and reads none of
// them: the engine answers the client's handshake, as Chrome computes it, and every
// frame after is the browser's and the client's. It ends with the key's grant, the
// session's running, or the edge.

// CDPSource opens a running browser session's CDP stream for an application's key.
type CDPSource interface {
	// OpenCDP is the CDP stream of session id for g, once the session is g's
	// application's and runs, or the refusal in the API's words.
	OpenCDP(ctx context.Context, g *webauth.Grant, id string) (*CDPStream, *api.Refusal)
}

// CDPStream is an open CDP stream: the relay stream to the session's engine, the life of
// the session's running, and what lets it go once the stream ends.
type CDPStream struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the session's running, which the stream ends with
	End    func()
}

// The CDP bounds: the streams one application holds open, and every application's,
// taken before anything is read.
const (
	cdpPerApplication = 64
	cdpAll            = 512
)

// cdps is the edge's CDP state, on its own lock.
type cdps struct {
	mu    sync.Mutex
	byApp map[string]int
	slots chan struct{}
}

// cdpGate is what a CDP request is refused for before anything about its caller is
// read: anything but a GET over HTTP/1.1, a request carrying an Origin (no browser
// page's script may reach a session's browser, as Chrome itself refuses one), a
// handshake that is not a WebSocket's, and every application's streams at their bound.
func (s *Server) cdpGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "CDP is a GET")

			return
		case len(r.Header.Values("Origin")) > 0:
			api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
				"a browser session's CDP is reached by a program, never from a page; a request with an Origin is refused")

			return
		case r.ProtoMajor != 1 || !webSocketHandshake(r):
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"CDP is a WebSocket upgrade over HTTP/1.1, version 13")

			return
		}

		select {
		case s.cdps.slots <- struct{}{}:
			defer func() { <-s.cdps.slots }()
		default:
			api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
				"the control plane holds as many CDP streams open as it may; try again")

			return
		}

		next.ServeHTTP(w, r)
	})
}

// webSocketHandshake says r is a WebSocket's opening handshake, version 13, whose key is
// sixteen bytes in base64: what the engine is sent of it.
func webSocketHandshake(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !headerListsToken(r.Header, "Connection", "upgrade") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		return false
	}

	keys := r.Header.Values("Sec-WebSocket-Key")
	if len(keys) != 1 {
		return false
	}

	key, err := base64.StdEncoding.DecodeString(keys[0])

	return err == nil && len(key) == 16
}

// headerListsToken says one of h's name fields lists token, compared without case.
func headerListsToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}

	return false
}

// cdp serves GET /api/v1/browser/sessions/{id}/cdp, which cdpGate and authenticated have
// let through with its grant.
func (s *Server) cdp(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "this request was not authenticated")

		return
	}

	if refused := api.RequireApplication(grant, webauth.ScopeBrowserSessions); refused != nil {
		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}

	release, ok := s.takeCDP(grant.Principal.ApplicationID)
	if !ok {
		api.WriteError(w, http.StatusTooManyRequests, api.CodeUnavailable,
			"the application holds as many CDP streams open as it may; close one first")

		return
	}
	defer release()

	st, refused := s.opts.Browsers.OpenCDP(r.Context(), grant, r.PathValue("id"))
	if refused != nil {
		if authorisationEnded(r, grant) {
			api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended")

			return
		}

		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}
	defer st.End()

	// ASKED AGAIN AT THE HANDOVER: a grant or a session that ended while the stream opened
	// refuses here, before the connection is taken, and the stream is closed.
	switch {
	case authorisationEnded(r, grant):
		_ = st.Stream.Close()

		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended")

		return
	case st.Life.Err() != nil:
		_ = st.Stream.Close()

		api.WriteError(w, http.StatusConflict, api.CodeConflict, "the browser session stopped running")

		return
	}

	// A STREAM IS LONG: the edge's read and write bounds are for its own small requests,
	// and a hijacked connection keeps them, so they are lifted here.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	// COUNTED BEFORE THE CONNECTION IS TAKEN: once hijacked, the server's shutdown no
	// longer sees it, and the edge's must.
	s.attaches.running.Add(1)
	defer s.attaches.running.Done()

	conn, buffered, err := rc.Hijack()
	if err != nil {
		_ = st.Stream.Close()

		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest, "CDP is a WebSocket upgrade over HTTP/1.1")

		return
	}
	defer conn.Close()

	// THE ENGINE'S HANDSHAKE, MADE HERE from the client's key and version alone: the
	// engine answers it for the client, as Chrome computes the answer from the key, and no
	// other header the client sent, its application's key above all, reaches the guest.
	handshake := "GET /devtools/browser HTTP/1.1\r\nHost: browser\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + r.Header.Get("Sec-WebSocket-Key") + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(st.Stream, handshake); err != nil {
		_ = st.Stream.Close()

		return
	}

	s.carryCDP(r.Context(), grant, st, conn, buffered)
}

// takeCDP holds a place for one more CDP stream of an application, and answers what
// gives it back; false when its places are taken.
func (s *Server) takeCDP(application string) (func(), bool) {
	s.cdps.mu.Lock()
	defer s.cdps.mu.Unlock()

	if s.cdps.byApp[application] >= cdpPerApplication {
		return nil, false
	}

	s.cdps.byApp[application]++

	return func() {
		s.cdps.mu.Lock()
		defer s.cdps.mu.Unlock()

		s.cdps.byApp[application]--
		if s.cdps.byApp[application] <= 0 {
			delete(s.cdps.byApp, application)
		}
	}, true
}

// carryCDP copies bytes between the client and the engine until either ends, the grant
// ends (a revocation of the key reaches it), the session stops running, or the edge
// stops; then both are closed. It reads nothing it carries.
func (s *Server) carryCDP(req context.Context, g *webauth.Grant, st *CDPStream, conn net.Conn,
	buffered *bufio.ReadWriter,
) {
	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopLife := context.AfterFunc(st.Life, endAuthority) //nolint:contextcheck // the session's running is a second lifetime the stream ends with
	defer stopLife()

	var wg sync.WaitGroup

	// WHAT THE CLIENT SENT AFTER ITS HANDSHAKE, already read into the server's buffer,
	// goes first.
	wg.Go(func() {
		defer endAuthority()

		_, _ = io.Copy(st.Stream, buffered.Reader) //nolint:errcheck // either end ending ends the stream
	})

	wg.Go(func() {
		defer endAuthority()

		_, _ = io.Copy(conn, st.Stream) //nolint:errcheck // either end ending ends the stream
	})

	<-authority.Done()

	// BOTH ENDS CLOSED, so each copy returns: the engine's stream, and the client's
	// connection, whose reader the first copy is blocked in.
	_ = st.Stream.Close()
	_ = conn.Close()

	wg.Wait()
}
