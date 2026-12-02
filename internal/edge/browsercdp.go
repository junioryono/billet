package edge

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455's accept is SHA-1's; it protects nothing
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
// the session's running, what lets it go once the stream ends, and what ends the relay
// stream at once, the client's input queued at the node with it, where Close would let
// that input reach the browser first.
type CDPStream struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the session's running, which the stream ends with
	End    func()
	Abort  func()
}

// The CDP bounds: the streams one application holds open, and every application's,
// taken before anything is read.
const (
	cdpPerApplication = 64
	cdpAll            = 512
)

// cdps is the edge's CDP state, on its own lock, and the bound on an engine's answer to
// its handshake.
type cdps struct {
	mu    sync.Mutex
	byApp map[string]int
	slots chan struct{}
	wait  time.Duration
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
		case r.ProtoMajor != 1 || r.ProtoMinor != 1 || !webSocketHandshake(r):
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
	versions := r.Header.Values("Sec-WebSocket-Version")
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !headerListsToken(r.Header, "Connection", "upgrade") ||
		len(versions) != 1 || versions[0] != "13" || r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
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

	// ASKED AGAIN AT THE HANDOVER: a grant or a session that ended while the stream opened
	// refuses here, before the connection is taken, and the stream is aborted.
	switch {
	case authorisationEnded(r, grant):
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended")

		return
	case st.Life.Err() != nil:
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusConflict, api.CodeConflict, "the browser session stopped running")

		return
	}

	// A STREAM IS LONG: the edge's read and write bounds are for its own small requests,
	// and a hijacked connection keeps them, so they are lifted here; carryCDP sets its own.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	// COUNTED BEFORE THE CONNECTION IS TAKEN, AND UNTIL ITS STREAM IS LET GO: once hijacked,
	// the server's shutdown no longer sees it, and the edge's must, its cleanup included.
	s.attaches.running.Add(1)
	defer s.attaches.running.Done()
	defer st.End()

	conn, buffered, err := rc.Hijack()
	if err != nil {
		st.Abort()

		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest, "CDP is a WebSocket upgrade over HTTP/1.1")

		return
	}
	defer conn.Close()

	s.carryCDP(r.Context(), grant, st, conn, buffered, r.Header.Get("Sec-WebSocket-Key"))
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

// The CDP stream's bounds: the engine's answer to the handshake, its size, and one write to
// a client that has stopped reading.
const (
	cdpHandshakeWait   = 15 * time.Second
	cdpHandshakeBytes  = 8 << 10
	cdpClientWriteWait = time.Minute
)

// webSocketGUID is RFC 6455's, which a handshake's answer is computed with.
const webSocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// acceptFor is the Sec-WebSocket-Accept a handshake of key is answered with.
func acceptFor(key string) string {
	sum := sha1.Sum([]byte(key + webSocketGUID)) //nolint:gosec // RFC 6455 computes the accept with SHA-1; it protects nothing

	return base64.StdEncoding.EncodeToString(sum[:])
}

// carryCDP makes the engine's handshake, answers the client with the edge's own 101 once
// the engine has answered it correctly, and then copies bytes between the two until
// either ends, the grant ends (a revocation of the key reaches it), the session stops
// running, or the edge stops. It reads nothing it carries after the handshake, and lets
// nothing of the engine's answer but its frames reach the client.
func (s *Server) carryCDP(req context.Context, g *webauth.Grant, st *CDPStream, conn net.Conn,
	buffered *bufio.ReadWriter, key string,
) {
	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopLife := context.AfterFunc(st.Life, endAuthority) //nolint:contextcheck // the session's running is a second lifetime the stream ends with
	defer stopLife()

	// BOUND FROM THE FIRST WRITE: a guest that never answers the handshake holds nothing
	// past it.
	handshake, cancelHandshake := context.WithTimeout(authority, s.cdps.wait)
	stopHandshake := context.AfterFunc(handshake, func() {
		if !errors.Is(handshake.Err(), context.Canceled) || authority.Err() != nil {
			st.Abort()
		}
	})

	engine, ok := s.cdpHandshake(st, buffered, key)

	stopHandshake()
	cancelHandshake()

	if !ok || authority.Err() != nil {
		st.Abort()
		writeRaw(conn, http.StatusBadGateway, "the browser session's browser did not take the connection")

		return
	}

	answer := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptFor(key) + "\r\n\r\n"
	if _, err := io.WriteString(conn, answer); err != nil {
		st.Abort()

		return
	}

	client := &deadlineWriter{conn: conn}

	var wg sync.WaitGroup

	wg.Go(func() {
		defer endAuthority()

		_, _ = io.Copy(st.Stream, conn) //nolint:errcheck // either end ending ends the stream
	})

	wg.Go(func() {
		defer endAuthority()

		// WHAT THE ENGINE SENT AFTER ITS ANSWER, already read with it, goes first.
		_, _ = io.Copy(client, engine) //nolint:errcheck // either end ending ends the stream
	})

	<-authority.Done()

	// THE RELAY ABORTED FOR AN AUTHORITY'S END, the session's or the edge's, so input queued
	// at the node never reaches the browser; closed when an end of the stream itself ended.
	if !g.Holds() || st.Life.Err() != nil || s.base.Err() != nil {
		st.Abort()
	} else {
		_ = st.Stream.Close()
	}

	_ = conn.Close()

	wg.Wait()
}

// cdpHandshake sends the engine a handshake made from key alone, and reads its answer:
// a 101 upgrading to a WebSocket with the accept key computes to, within
// cdpHandshakeBytes. It answers what of the engine's stream follows the answer. A client
// that sent anything past its own handshake is refused: nothing it sends reaches the
// guest before the upgrade.
func (s *Server) cdpHandshake(st *CDPStream, buffered *bufio.ReadWriter, key string) (io.Reader, bool) {
	if buffered.Reader.Buffered() > 0 {
		return nil, false
	}

	// THE ENGINE'S HANDSHAKE, MADE HERE from the client's key and version alone: no other
	// header the client sent, its application's key above all, reaches the guest.
	request := "GET /devtools/browser HTTP/1.1\r\nHost: browser\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(st.Stream, request); err != nil {
		return nil, false
	}

	engine := bufio.NewReaderSize(io.LimitReader(st.Stream, cdpHandshakeBytes), cdpHandshakeBytes)

	resp, err := http.ReadResponse(engine, nil)
	if err != nil {
		return nil, false
	}

	ok := resp.StatusCode == http.StatusSwitchingProtocols && strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") &&
		resp.Header.Get("Sec-WebSocket-Accept") == acceptFor(key)

	// A 101 HAS NO BODY; a refusal's is drained within the bytes the handshake may take.
	_ = resp.Body.Close()

	// THE FRAMES THE ENGINE SENT WITH ITS ANSWER, then the rest of its stream, unbounded.
	return io.MultiReader(io.LimitReader(engine, int64(engine.Buffered())), st.Stream), ok
}

// deadlineWriter is a client connection each write to which must finish within
// cdpClientWriteWait: a client that stopped reading holds nothing past it.
type deadlineWriter struct{ conn net.Conn }

func (d *deadlineWriter) Write(p []byte) (int, error) {
	if err := d.conn.SetWriteDeadline(time.Now().Add(cdpClientWriteWait)); err != nil {
		return 0, err
	}

	return d.conn.Write(p)
}

// writeRaw answers a hijacked connection with status and a refusal's body.
func writeRaw(conn net.Conn, status int, message string) {
	body, err := json.Marshal(api.ErrorResponse{Error: api.ErrorBody{Code: api.CodeUnavailable, Message: message}})
	if err != nil {
		return
	}

	_ = conn.SetWriteDeadline(time.Now().Add(cdpHandshakeWait)) //nolint:errcheck // the close that follows ends it regardless
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n"+
		"Connection: close\r\n\r\n%s", status, http.StatusText(status), len(body), body)
}
