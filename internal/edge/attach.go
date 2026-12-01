package edge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// ATTACH OVER THE EDGE (ADR-040): a terminal in one of the person's running
// workspaces, as a WebSocket on the public origin carrying one relay frame a message,
// over a stream the plane opens on the workspace's node's relay channel. The edge
// decides what a request may be before it upgrades it, and why a stream ended when it
// closes it; who may attach is the API's decision, which the source asks.

// AttachProtocol is the subprotocol attach speaks (the contract agreed between #511
// and #517).
const AttachProtocol = "billet.attach.v1"

// AttachSource opens a terminal in a workspace for a grant that may have one.
type AttachSource interface {
	// Open is the terminal of workspace id for g, once the API decided g's person
	// may attach to it and GitHub proved them able to write to it again, or the
	// refusal in the API's words.
	Open(ctx context.Context, g *webauth.Grant, id string) (*Attachment, *api.Refusal)
	// Recheck asks the same again of an open attachment, at the edge's recheck
	// interval: nil while it still stands.
	Recheck(ctx context.Context, g *webauth.Grant, id string) *api.Refusal
}

// Attachment is an open terminal: the relay stream to the guest, and the life of the
// workspace's binding to the compute it was opened on, which End lets go.
type Attachment struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the workspace's binding, which the stream ends with
	End    func()
}

// The attach bounds: the attaches one person holds open, and every person's, taken
// before anything is read.
const (
	attachPerOwner = 8
	attachAll      = 128
)

// attaches is the edge's attach state, on its own lock.
type attaches struct {
	mu      sync.Mutex
	byOwner map[string]int
	slots   chan struct{}
}

// The reasons a stream is closed with: billet's words, never the guest's.
const (
	reasonExited    = "the shell exited"
	reasonAuthEnded = "the authorisation ended"
	reasonMoved     = "the workspace no longer runs where this terminal reached it"
	reasonStopping  = "the control plane is stopping"
	reasonRelayLost = "the relay to the workspace ended"
	reasonNotAFrame = "a message that is not one frame this terminal reads"
)

// attach serves GET /api/v1/workspaces/{id}/attach, which authenticated has let through
// with its grant.
func (s *Server) attach(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "this request was not authenticated")

		return
	}

	// EVERYTHING THAT CAN REFUSE DOES SO BEFORE THE UPGRADE, so a client reads a refusal
	// as the API's error, in the order ADR-040 states.
	if len(r.Header.Values("Origin")) > 0 && !webauth.OriginIs(r, s.opts.Origin) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

		return
	}

	if !websocket.Offers(r, AttachProtocol) {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"attach is a WebSocket upgrade offering the "+AttachProtocol+" subprotocol")

		return
	}

	release, status := s.takeAttach(grant)
	if status != 0 {
		api.WriteError(w, status, api.CodeUnavailable, "as many terminals are open as may be; close one first")

		return
	}
	defer release()

	id := r.PathValue("id")

	att, refused := s.opts.Attach.Open(r.Context(), grant, id)
	if refused != nil {
		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}
	defer att.End()

	// A TERMINAL IS LONG: the edge's read and write bounds are for its own small
	// requests, and a hijacked connection keeps them, so they are lifted here. What ends
	// a terminal is the causes relayAttach closes it for. (The library clears the write
	// deadline on accept itself today; both are lifted here so no version decides.)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	conn, err := websocket.Accept(w, r, AttachProtocol)
	if err != nil {
		_ = att.Stream.Close()

		return
	}

	s.relayAttach(r.Context(), conn, grant, id, att)
}

// takeAttach holds a place for one more attach of g's person, and answers what gives it
// back; or the status a refusal answers with when the person's or every person's
// places are taken.
func (s *Server) takeAttach(g *webauth.Grant) (func(), int) {
	owner := g.Principal.Issuer + "/" + g.Principal.Subject

	s.attaches.mu.Lock()
	defer s.attaches.mu.Unlock()

	if s.attaches.byOwner[owner] >= attachPerOwner {
		return nil, http.StatusTooManyRequests
	}

	select {
	case s.attaches.slots <- struct{}{}:
	default:
		return nil, http.StatusServiceUnavailable
	}

	s.attaches.byOwner[owner]++

	return func() {
		<-s.attaches.slots

		s.attaches.mu.Lock()
		defer s.attaches.mu.Unlock()

		s.attaches.byOwner[owner]--

		if s.attaches.byOwner[owner] <= 0 {
			delete(s.attaches.byOwner, owner)
		}
	}, 0
}

// attachEnd is why a stream ended, as the side that saw it says.
type attachEnd struct {
	mu         sync.Mutex
	exited     bool
	notFrame   bool
	recheck    bool
	clientGone bool
}

func (e *attachEnd) set(f func(*attachEnd)) {
	e.mu.Lock()
	defer e.mu.Unlock()

	f(e)
}

// relayAttach carries frames between the client and the guest until either ends, the
// grant ends, the binding ends or the edge stops, and closes the stream with the code
// that says which (ADR-040), each cause asked in the order the ADR gives.
func (s *Server) relayAttach(req context.Context, conn *websocket.Conn, g *webauth.Grant, id string,
	att *Attachment,
) {
	ctx, cancel := g.Bind(req)
	defer cancel()

	stopBinding := context.AfterFunc(att.Life, cancel) //nolint:contextcheck // the binding is a second lifetime the stream ends with
	defer stopBinding()

	var end attachEnd

	var wg sync.WaitGroup

	// THE CONNECTION'S OWN READS AND WRITES OUTLIVE ctx: the library closes a connection
	// outright when a read's or a write's context ends, which would leave the client no
	// close code. They end with the bounded close below instead.
	wire := context.WithoutCancel(req)

	// THE GUEST'S FRAMES, one a message; an Exit is sent on and ends the stream.
	wg.Go(func() {
		defer cancel()

		for {
			f, err := relay.ReadFrame(att.Stream)
			if err != nil {
				return
			}

			var msg bytes.Buffer
			if err := relay.WriteFrame(&msg, f.Kind, f.Payload); err != nil {
				return
			}

			if err := conn.WriteMessage(wire, msg.Bytes()); err != nil {
				return
			}

			if f.Kind == relay.KindExit {
				end.set(func(e *attachEnd) { e.exited = true })

				return
			}
		}
	})

	// THE CLIENT'S MESSAGES, each exactly one frame of data or a window's size.
	wg.Go(func() {
		defer cancel()

		for {
			msg, err := conn.ReadMessage(wire)
			if err != nil {
				// A TEXT MESSAGE IS NOT A FRAME; any other end of the client's reading,
				// while nothing here ended it, is the client gone.
				switch {
				case errors.Is(err, websocket.ErrText):
					end.set(func(e *attachEnd) { e.notFrame = true })
				case ctx.Err() == nil:
					end.set(func(e *attachEnd) { e.clientGone = true })
				}

				return
			}

			if !clientFrame(msg) {
				end.set(func(e *attachEnd) { e.notFrame = true })

				return
			}

			if _, err := att.Stream.Write(msg); err != nil {
				return
			}
		}
	})

	// THE OWNER IS PROVED AGAIN while the terminal is open, as a request would be.
	wg.Go(func() {
		tick := time.NewTicker(s.opts.Recheck)
		defer tick.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}

			if s.opts.Attach.Recheck(ctx, g, id) != nil {
				end.set(func(e *attachEnd) { e.recheck = true })
				cancel()

				return
			}
		}
	})

	<-ctx.Done()

	code, reason := s.attachClose(g, att, &end)

	// THE GUEST'S STREAM FIRST, so its reader ends; then the client's, within its bound.
	_ = att.Stream.Close()

	if code == 0 {
		conn.Close(websocket.CloseNormal, "")
	} else {
		conn.Close(code, reason)
	}

	wg.Wait()
}

// attachClose is the code and reason a stream that ended is closed with, each cause
// asked in ADR-040's order; 0 for a client that went away of its own accord.
func (s *Server) attachClose(g *webauth.Grant, att *Attachment, end *attachEnd) (int, string) {
	end.mu.Lock()
	defer end.mu.Unlock()

	switch {
	case end.exited:
		return websocket.CloseNormal, reasonExited
	case end.clientGone:
		return 0, ""
	// THE EDGE STOPPING BEFORE THE GRANT: every grant derives from the edge's life, so a
	// stopping edge has ended the grant too, and the client is told the edge stopped.
	case s.base.Err() != nil:
		return websocket.CloseGoingAway, reasonStopping
	case end.recheck || !g.Holds():
		return websocket.CloseAuthorisationEnded, reasonAuthEnded
	case att.Life.Err() != nil:
		return websocket.CloseMoved, reasonMoved
	case end.notFrame:
		return websocket.CloseUnsupported, reasonNotAFrame
	default:
		return websocket.CloseRelayLost, reasonRelayLost
	}
}

// clientFrame says msg is exactly one relay frame of a kind a client sends: data or its
// window's size, never an exit.
func clientFrame(msg []byte) bool {
	r := bytes.NewReader(msg)

	f, err := relay.ReadFrame(r)
	if err != nil || r.Len() != 0 {
		return false
	}

	return f.Kind == relay.KindData || f.Kind == relay.KindResize
}
