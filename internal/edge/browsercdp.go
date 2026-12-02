package edge

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455's accept is SHA-1's; it protects nothing
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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
	if !asciiEqualFold(r.Header.Get("Upgrade"), "websocket") || !headerListsToken(r.Header, "Connection", "upgrade") ||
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
			if asciiEqualFold(strings.Trim(t, " \t"), token) {
				return true
			}
		}
	}

	return false
}

// asciiEqualFold is whether a and b are equal under ASCII case folding alone, as HTTP's
// tokens are: Unicode's folds a Kelvin sign to a k.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range len(a) {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}

	return true
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}

	return c
}

// fieldNamesAreTokens is whether every field name in h is an HTTP token: a name with a
// space in it, which Go's reader keeps as written, escapes every check by its name.
func fieldNamesAreTokens(h http.Header) bool {
	for name := range h {
		if name == "" {
			return false
		}

		for i := range len(name) {
			if !tokenByte(name[i]) {
				return false
			}
		}
	}

	return true
}

// tokenByte is whether c may be in an HTTP token (RFC 9110's tchar).
func tokenByte(c byte) bool {
	switch {
	case '0' <= c && c <= '9', 'a' <= lower(c) && lower(c) <= 'z':
		return true
	default:
		return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
	}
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
// nothing of the engine's HTTP answer reach the client.
func (s *Server) carryCDP(req context.Context, g *webauth.Grant, st *CDPStream, conn net.Conn,
	buffered *bufio.ReadWriter, key string,
) {
	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopLife := context.AfterFunc(st.Life, endAuthority) //nolint:contextcheck // the session's running is a second lifetime the stream ends with
	defer stopLife()

	// THE CLIENT'S CONNECTION ENDS WITH ITS AUTHORITY, whatever is writing to it: a 101 or
	// a frame a client is not reading is interrupted, never waited out.
	stopConn := context.AfterFunc(authority, func() { _ = transportOf(conn).Close() })
	defer stopConn()

	engine, ok := s.cdpHandshake(authority, st, conn, buffered.Reader, key)
	if !ok || authority.Err() != nil {
		st.Abort()
		writeRaw(conn, http.StatusBadGateway, "the browser session's browser did not take the connection")

		return
	}

	client := &deadlineWriter{conn: conn}

	answer := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptFor(key) + "\r\n\r\n"
	if _, err := io.WriteString(client, answer); err != nil || authority.Err() != nil {
		st.Abort()

		return
	}

	// THE FIRST COPY TO END SAYS HOW: an end of either side's stream closes the relay as
	// usual, and a failure resets it.
	ended := make(chan error, 2)

	var wg sync.WaitGroup

	wg.Go(func() {
		// THE CONNECTION ITSELF, what net/http buffered being empty.
		_, err := io.Copy(st.Stream, conn)
		ended <- err

		endAuthority()
	})

	wg.Go(func() {
		// WHAT THE ENGINE SENT AFTER ITS ANSWER, already read with it, goes first.
		_, err := io.Copy(client, engine)
		ended <- err

		endAuthority()
	})

	<-authority.Done()

	clean := false

	select {
	case err := <-ended:
		clean = err == nil
	default:
	}

	if closesAsUsual(s.base, req, clean, g, st) {
		_ = st.Stream.Close()
	} else {
		st.Abort()
	}

	_ = conn.Close()

	wg.Wait()
}

// closesAsUsual is whether a CDP stream's relay is closed as usual, letting the node
// deliver what was queued: only when a copy ended cleanly, an end of the stream itself,
// and every authority still stands. An authority's end, the request's, the grant's, the
// session's or the edge's, resets it as lost, even when an end arrived beside it.
func closesAsUsual(edge, req context.Context, clean bool, g *webauth.Grant, st *CDPStream) bool {
	return clean && req.Err() == nil && g.Holds() && st.Life.Err() == nil && edge.Err() == nil
}

// transportOf is what a connection is carried on: a TLS connection's own, which closes
// without waiting for a write the TLS layer holds.
func transportOf(conn net.Conn) net.Conn {
	if t, ok := conn.(*tls.Conn); ok {
		return t.NetConn()
	}

	return conn
}

// cdpHandshake sends the engine a handshake made from key alone, and reads its answer
// within s.cdps.wait and cdpHandshakeBytes, as one outcome: the answer, or the bound.
// It answers what of the engine's stream follows the answer, and false for an answer
// that is not the upgrade asked for, for silence, and for a client that sent anything
// before its own upgrade was answered.
func (s *Server) cdpHandshake(authority context.Context, st *CDPStream, conn net.Conn, client *bufio.Reader,
	key string,
) (io.Reader, bool) {
	if client.Buffered() > 0 {
		return nil, false
	}

	handshake, cancel := context.WithTimeout(authority, s.cdps.wait)
	defer cancel()

	type answered struct {
		engine io.Reader
		ok     bool
	}

	done := make(chan answered, 1)

	// THE ENGINE'S ANSWER, read beside the bound: a relay write or read the bound ends is
	// ended by the abort that follows, and nothing here waits for it.
	go func() {
		engine, ok := engineAnswer(st.Stream, key)
		done <- answered{engine, ok}
	}()

	var a answered

	select {
	case a = <-done:
	case <-handshake.Done():
		return nil, false
	}

	// AN ANSWER READY BESIDE THE BOUND, which select may choose, is past it.
	if handshake.Err() != nil || !a.ok || clientSpoke(conn, client) {
		return nil, false
	}

	return a.engine, true
}

// engineAnswer writes the engine's handshake to stream and reads its answer: an HTTP/1.1
// 101 upgrading to a WebSocket with the accept key computes to, once, with no body and
// nothing negotiated that was not offered.
func engineAnswer(stream io.ReadWriter, key string) (io.Reader, bool) {
	// THE ENGINE'S HANDSHAKE, MADE HERE from the client's key and version alone: no other
	// header the client sent, its application's key above all, reaches the guest.
	request := "GET /devtools/browser HTTP/1.1\r\nHost: browser\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(stream, request); err != nil {
		return nil, false
	}

	engine := bufio.NewReaderSize(io.LimitReader(stream, cdpHandshakeBytes), cdpHandshakeBytes)

	resp, err := http.ReadResponse(engine, nil)
	if err != nil {
		return nil, false
	}

	accepts := resp.Header.Values("Sec-WebSocket-Accept")
	upgrades := resp.Header.Values("Upgrade")

	// GO'S REVERSE PROXY, the guest's, answers a 101 with Connection, the accept and
	// Upgrade, and no length (Go 1.26, measured 2026-12-01).
	ok := resp.ProtoMajor == 1 && resp.ProtoMinor == 1 && resp.StatusCode == http.StatusSwitchingProtocols &&
		fieldNamesAreTokens(resp.Header) && len(upgrades) == 1 && asciiEqualFold(upgrades[0], "websocket") &&
		headerListsToken(resp.Header, "Connection", "upgrade") &&
		len(accepts) == 1 && accepts[0] == acceptFor(key) &&
		len(resp.Header.Values("Content-Length")) == 0 && len(resp.Header.Values("Transfer-Encoding")) == 0 &&
		len(resp.TransferEncoding) == 0 &&
		len(resp.Header.Values("Sec-WebSocket-Extensions")) == 0 && len(resp.Header.Values("Sec-WebSocket-Protocol")) == 0

	// A 101 HAS NO BODY, so its close reads nothing; a refusal's body is never read, and
	// the relay it came on is aborted.
	if !ok {
		return nil, false
	}

	_ = resp.Body.Close()

	// WHAT THE ENGINE SENT AFTER ITS ANSWER, then the rest of its stream, unbounded.
	return io.MultiReader(io.LimitReader(engine, int64(engine.Buffered())), stream), ok
}

// clientSpoke is whether the client sent anything while its upgrade was being asked of
// the engine, or could not be told not to have: a client speaks only after its 101.
func clientSpoke(conn net.Conn, client *bufio.Reader) bool {
	if client.Buffered() > 0 {
		return true
	}

	// A READ THAT WAITS A MOMENT: one whose deadline has already passed is refused before
	// it reads what the connection holds.
	// BOTH DIRECTIONS: a TLS read may write, a key update's answer or an alert.
	if err := conn.SetDeadline(time.Now().Add(cdpQuietWait)); err != nil {
		return true
	}

	// THE CONNECTION ITSELF: what net/http buffered is empty, and its reader is net/http's.
	n, err := conn.Read(make([]byte, 1))

	if reset := conn.SetDeadline(time.Time{}); reset != nil {
		return true
	}

	return n > 0 || !errors.Is(err, os.ErrDeadlineExceeded)
}

// cdpQuietWait is how long the client's connection is read to tell it sent nothing.
const cdpQuietWait = 5 * time.Millisecond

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

	if err := conn.SetWriteDeadline(time.Now().Add(cdpHandshakeWait)); err != nil {
		return
	}

	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n"+
		"Connection: close\r\n\r\n%s", status, http.StatusText(status), len(body), body)
}
