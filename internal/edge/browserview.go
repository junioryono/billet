package edge

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// A BROWSER SESSION'S LIVE VIEW (#1022; #1026 builds what a person sees it through):
// GET /api/v1/browser/sessions/{id}/view, a WebSocket a viewer opens with a token its
// application minted for that one session. The token is the request's one credential:
// it travels in the WebSocket's subprotocols, never in the URL, and a request carrying
// an Authorization is refused. A viewer is a browser on the application's own site, so
// any Origin is accepted: nothing ambient authorises the request, only the token it
// sends. The edge terminates the WebSocket and carries the engine's live-view frames,
// one a message: every frame the engine sends to the viewer, and, for a token of input
// alone, each message the viewer sends that is exactly one frame within the engine's
// bound. A view ends with its token's revocation, its key's, its session's end, or the
// edge's, and its relay is reset as lost at every end, so input queued at the node
// never reaches the browser after its authority ended.

// ViewSource is where the edge opens a session's live view by the token its viewer
// holds, and learns which tokens were revoked.
type ViewSource interface {
	// OpenView opens session id's view by the token whose SHA-256 is tokenHash. Every
	// refusal of the token itself answers alike.
	OpenView(ctx context.Context, id, tokenHash string) (*ViewStream, *api.Refusal)
	// ViewsRevokedSince is the tokens revoked after the cursor, oldest first, at most
	// limit.
	ViewsRevokedSince(ctx context.Context, since time.Time, after string, limit int) ([]EndedSession, error)
	// ViewsStanding says, of each id read, whether a view it opened may stay open; an
	// id absent from the answer names no token.
	ViewsStanding(ctx context.Context, ids []string, now time.Time) (map[string]bool, error)
}

// ViewStream is an open live view: the relay stream to the engine's view or input
// port, the life of the session's running, what lets it go and what resets it, and
// whose it is.
type ViewStream struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the session's running, which the view ends with
	End    func()
	Abort  func()
	// ApplicationID and KeyID are the session's application and the key that minted
	// the token, which the view is held to; ViewID is the token's own id.
	ApplicationID, KeyID, ViewID string
	// Input says the token takes input: the viewer's frames are carried to the engine.
	Input bool
}

// The live view's bounds: the views an application and the edge hold at once, the
// engine's largest frame, a viewer's, and one write to a viewer that stopped reading.
const (
	viewPerApplication = 64
	viewAll            = 512
	maxEngineFrame     = 16 << 20
	maxViewerFrame     = 64 << 10
	viewWriteWait      = 10 * time.Second
)

// views is the edge's live-view state, on its own lock.
type views struct {
	mu    sync.Mutex
	byApp map[string]int
	slots chan struct{}
	// held is the grants of the views open, by their token's id, which the watch ends
	// when the token is revoked.
	held inflight
}

var refuseLiveView = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound, Message: "no such live view"}

// viewGate is what a view is refused for before its token is read: anything but a GET,
// a request carrying an Authorization (the token is its one credential), a handshake
// that is not a WebSocket's offering the live view's subprotocol, and every
// application's views at their bound.
func (s *Server) viewGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "a live view is a GET")

			return
		case len(r.Header.Values("Authorization")) > 0:
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"a live view takes its token alone, in its subprotocols")

			return
		case !websocket.Offers(r, api.LiveViewSubprotocol):
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"a live view is a WebSocket upgrade offering the "+api.LiveViewSubprotocol+" subprotocol")

			return
		}

		select {
		case s.views.slots <- struct{}{}:
			defer func() { <-s.views.slots }()
		default:
			api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
				"the control plane holds as many live views open as it may; try again")

			return
		}

		next.ServeHTTP(w, r)
	})
}

// liveViewToken is the token a request offers in its subprotocols: exactly one offer
// of api.LiveViewTokenProtocol followed by a live view's token, whole.
func liveViewToken(r *http.Request) (string, bool) {
	var found []string

	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(v, ",") {
			if t, ok := strings.CutPrefix(strings.Trim(p, " \t"), api.LiveViewTokenProtocol); ok {
				found = append(found, t)
			}
		}
	}

	if len(found) != 1 || !strings.HasPrefix(found[0], webauth.LiveViewTokenPrefix) ||
		len(found[0]) != len(webauth.LiveViewTokenPrefix)+mintedTokenChars ||
		tokenRun(found[0][len(webauth.LiveViewTokenPrefix):]) != mintedTokenChars {
		return "", false
	}

	return found[0], true
}

// view serves GET /api/v1/browser/sessions/{id}/view, which viewGate has let through.
func (s *Server) view(w http.ResponseWriter, r *http.Request) {
	token, ok := liveViewToken(r)
	if !ok {
		api.WriteError(w, refuseLiveView.Status, refuseLiveView.Code, refuseLiveView.Message)

		return
	}

	st, refused := s.opts.Views.OpenView(r.Context(), r.PathValue("id"), webauth.HashOf(token))
	if refused != nil {
		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}

	release, ok := s.takeView(st.ApplicationID)
	if !ok {
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusTooManyRequests, api.CodeUnavailable,
			"the application holds as many live views open as it may; close one first")

		return
	}
	defer release()

	// THE VIEW'S OWN GRANT, held to the key that minted its token and to the token, so a
	// revocation of either ends it; it is in no request's context, and reaches nothing
	// but this view.
	g := webauth.NewApplicationGrant(s.base, webauth.Principal{Kind: webauth.KindApplication, //nolint:contextcheck // a view's grant lives as long as the edge, not the request
		Issuer: webauth.IssuerApplication, Subject: "live view", ApplicationID: st.ApplicationID, KeyID: st.KeyID},
		nil, time.Time{})
	defer g.End()

	unholdKey := s.holdForKey(st.KeyID, g)
	defer unholdKey()

	unholdView := s.holdForView(st.ViewID, g)
	defer unholdView()

	if st.Life.Err() != nil {
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusConflict, api.CodeConflict, "the browser session stopped running")

		return
	}

	// A VIEW IS LONG: the edge's read bound is for its own small requests, and a write
	// stays bounded through the upgrade, which clears both.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})                       //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Now().Add(cdpHandshakeWait)) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to set

	// COUNTED BEFORE THE UPGRADE, AND UNTIL ITS STREAM IS LET GO: once hijacked, the
	// server's shutdown no longer sees it, and the edge's must, its cleanup included.
	s.attaches.running.Add(1)
	defer s.attaches.running.Done()
	defer st.End()

	conn, err := websocket.Accept(w, r, api.LiveViewSubprotocol)
	if err != nil {
		st.Abort()

		return
	}

	s.relayView(r.Context(), conn, g, st)
}

// takeView holds a place for one more view of an application, and answers what gives
// it back; false when its places are taken.
func (s *Server) takeView(application string) (func(), bool) {
	s.views.mu.Lock()
	defer s.views.mu.Unlock()

	if s.views.byApp[application] >= viewPerApplication {
		return nil, false
	}

	s.views.byApp[application]++

	return func() {
		s.views.mu.Lock()
		defer s.views.mu.Unlock()

		s.views.byApp[application]--
		if s.views.byApp[application] <= 0 {
			delete(s.views.byApp, application)
		}
	}, true
}

// holdForView holds g under a live view's token until the returned function is called:
// the watch ends every grant held under a token that is revoked.
func (s *Server) holdForView(viewID string, g *webauth.Grant) func() {
	s.views.held.add(viewID, g)

	return func() { s.views.held.remove(viewID, g) }
}

// viewSource is the live views' tokens as a held source.
func (s *Server) viewSource() heldSource {
	return heldSource{what: "live view", set: &s.views.held, endedSince: s.opts.Views.ViewsRevokedSince,
		standing: s.opts.Views.ViewsStanding}
}

// relayView carries the engine's frames to the viewer, and the viewer's to the engine
// for a token of input, until either ends, the grant ends (its token or its key revoked),
// the session stops running, or the edge stops; then it resets the relay and closes
// the WebSocket with the code that says why.
func (s *Server) relayView(req context.Context, conn *websocket.Conn, g *webauth.Grant, st *ViewStream) {
	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopLife := context.AfterFunc(st.Life, endAuthority) //nolint:contextcheck // the session's running is a second lifetime the view ends with
	defer stopLife()

	// THE CONNECTION'S OWN READS AND WRITES OUTLIVE THE AUTHORITY: the library closes a
	// connection outright when a read's or a write's context ends, which would leave the
	// viewer no close code. They end with the bounded close below.
	wire := context.WithoutCancel(req)

	var wg sync.WaitGroup

	// THE ENGINE'S FRAMES, one a message, each within the engine's bound, and each write
	// to a viewer within viewWriteWait: a viewer that stops reading holds nothing past it.
	wg.Go(func() {
		defer endAuthority()

		for {
			frame, err := readEngineFrame(st.Stream)
			if err != nil || authority.Err() != nil {
				return
			}

			write, cancel := context.WithTimeout(wire, viewWriteWait)
			err = conn.WriteMessage(write, frame)

			cancel()

			if err != nil {
				return
			}
		}
	})

	// THE VIEWER'S MESSAGES: each exactly one frame, carried for a token of input alone;
	// a token of view sends nothing on.
	wg.Go(func() {
		defer endAuthority()

		for {
			msg, err := conn.ReadMessage(wire)
			if err != nil || !viewerFrame(msg) || authority.Err() != nil {
				return
			}

			if !st.Input {
				continue
			}

			if _, err := st.Stream.Write(msg); err != nil {
				return
			}
		}
	})

	<-authority.Done()

	// EVERY END RESETS THE RELAY AS LOST, as a CDP stream's does: no input queued at the
	// node reaches the browser after its authority ended.
	st.Abort()

	code, reason := websocket.CloseNormal, ""

	switch {
	case !g.Holds():
		code, reason = websocket.CloseAuthorisationEnded, "the live view's token or its key was revoked"
	case st.Life.Err() != nil:
		code, reason = websocket.CloseMoved, "the browser session stopped running"
	case s.base.Err() != nil:
		code, reason = websocket.CloseGoingAway, "the control plane is stopping"
	}

	conn.Close(code, reason)

	wg.Wait()
}

// errEngineFrame is an engine frame past the bound.
var errEngineFrame = errors.New("edge: an engine frame past the bound")

// readEngineFrame reads one live-view frame from the engine whole, as one message: its
// kind, its four-byte big-endian length, and its payload, at most maxEngineFrame.
func readEngineFrame(r io.Reader) ([]byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}

	n := binary.BigEndian.Uint32(head[1:])
	if n > maxEngineFrame {
		return nil, errEngineFrame
	}

	frame := make([]byte, 5+int(n))
	copy(frame, head[:])

	if _, err := io.ReadFull(r, frame[5:]); err != nil {
		return nil, err
	}

	return frame, nil
}

// viewerFrame says msg is exactly one live-view frame within the viewer's bound.
func viewerFrame(msg []byte) bool {
	return len(msg) >= 5 && len(msg)-5 <= maxViewerFrame && int(binary.BigEndian.Uint32(msg[1:5])) == len(msg)-5
}
