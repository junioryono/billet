package edge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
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
// workspace's binding to the compute it was opened on, which End lets go. Abort ends the
// stream at once, what the client sent and the node has not delivered with it, where
// Close would let it be delivered first.
type Attachment struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the workspace's binding, which the stream ends with
	End    func()
	Abort  func()
	// Shared says the terminal is a collaborator's, not the owner's (#1322): its every
	// recheck proves two people through GitHub rather than one, so it holds two of the
	// places every person's terminals share.
	Shared bool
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
	// running is every terminal being served past its upgrade, which a server's
	// shutdown does not wait for: WaitAttaches does.
	running sync.WaitGroup
	// recheckWait is attachRecheckWait, which a test shortens before it attaches.
	recheckWait time.Duration
	// onDrain, a test's, runs as a terminal whose relay ended waits for the guest's last
	// frames, handed the guest reader's end; closeWait, a test's, replaces the close's
	// bound when it is not zero.
	onDrain   func(guestDone <-chan struct{})
	closeWait time.Duration
}

// attachShareRecheck is the longest a terminal on a share goes without GitHub asked again
// whether its collaborator, and its owner, may still write (ADR-051).
const attachShareRecheck = 5 * time.Minute

// attachRecheckEvery is how often a terminal is asked again: the deployment's recheck, and
// for a terminal on a share never less often than attachShareRecheck.
func attachRecheckEvery(recheck time.Duration, shared bool) time.Duration {
	if shared {
		return min(recheck, attachShareRecheck)
	}

	return recheck
}

// WaitAttaches waits, until ctx ends, for every terminal being served to close: the
// edge's stopping closes each with 1001, and a process that exits first would leave a
// client no code.
func (s *Server) WaitAttaches(ctx context.Context) {
	done := make(chan struct{})

	go func() {
		defer close(done)

		s.attaches.running.Wait()
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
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

// attachGate is what an attach is refused for before anything about its caller is read,
// in ADR-040's order: anything but a GET, another origin, a handshake that is not a
// WebSocket's offering exactly AttachProtocol, and every person's attaches at their
// bound. Then it is authenticated (next) and served.
func (s *Server) attachGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "attach is a GET")

			return
		}

		if len(r.Header.Values("Origin")) > 0 && !webauth.OriginIs(r, s.opts.Origin) {
			api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

			return
		}

		if !websocket.Offers(r, AttachProtocol) {
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"attach is a WebSocket upgrade offering the "+AttachProtocol+" subprotocol")

			return
		}

		select {
		case s.attaches.slots <- struct{}{}:
			defer func() { <-s.attaches.slots }()
		default:
			api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
				"the control plane holds as many terminals open as it may; try again")

			return
		}

		next.ServeHTTP(w, r)
	})
}

// attach serves GET /api/v1/workspaces/{id}/attach, which attachGate and authenticated
// have let through with its grant.
func (s *Server) attach(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "this request was not authenticated")

		return
	}

	release, ok := s.takeAttach(grant)
	if !ok {
		api.WriteError(w, http.StatusTooManyRequests, api.CodeUnavailable,
			"you hold as many terminals open as you may; close one first")

		return
	}
	defer release()

	id := r.PathValue("id")

	// A SECOND PLACE, taken before the terminal opens where one is free, in case it is a
	// collaborator's: its rechecks ask GitHub about the owner and the collaborator both,
	// and the bound on every person's terminals is what keeps those asks within an
	// installation's hourly limit. An owner's terminal gives it back once it opened.
	second := false

	select {
	case s.attaches.slots <- struct{}{}:
		second = true
	default:
	}

	defer func() {
		if second {
			<-s.attaches.slots
		}
	}()

	att, refused := s.opts.Attach.Open(r.Context(), grant, id)
	if refused != nil {
		// A GRANT THAT ENDED WHILE THE TERMINAL OPENED is why it was refused, whatever the
		// open that it cancelled answered, and so is the proxy's token the request came
		// through.
		if authorisationEnded(r, grant) {
			api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended; sign in again")

			return
		}

		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}
	defer att.End()

	// ASKED AGAIN AT THE HANDOVER: a grant or a binding that ended while the terminal
	// opened refuses here, before the upgrade, and the stream opened for it is closed.
	switch {
	case authorisationEnded(r, grant):
		att.Abort()

		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended; sign in again")

		return
	case att.Life.Err() != nil:
		att.Abort()

		// WHY THE BINDING ENDED, as the source answers it within its bound: a ledger that
		// could not tell is 503, a workspace that stopped 409, and moved otherwise; and a
		// grant that ended meanwhile is why, whatever the source said.
		refused := s.askWithin(r.Context(), func(ctx context.Context) *api.Refusal {
			return s.opts.Attach.Recheck(ctx, grant, id)
		})

		switch {
		case authorisationEnded(r, grant):
			api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "the authorisation ended; sign in again")
		case refused != nil:
			api.WriteError(w, refused.Status, refused.Code, refused.Message)
		default:
			api.WriteError(w, http.StatusConflict, api.CodeConflict, "the workspace moved while its terminal opened; try again")
		}

		return
	}

	// A COLLABORATOR'S TERMINAL HOLDS ITS SECOND PLACE, and is refused without one; an
	// owner's gives it back.
	switch {
	case att.Shared && !second:
		att.Abort()

		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the control plane holds as many terminals open as it may; try again")

		return
	case !att.Shared && second:
		second = false
		<-s.attaches.slots
	}

	// A TERMINAL IS LONG: the edge's read and write bounds are for its own small
	// requests, and a hijacked connection keeps them, so they are lifted here. What ends
	// a terminal is the causes relayAttach closes it for. (The library clears the write
	// deadline on accept itself today; both are lifted here so no version decides.)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	// COUNTED BEFORE THE UPGRADE: once the connection is hijacked the server's shutdown
	// no longer sees it, and the edge's must.
	s.attaches.running.Add(1)
	defer s.attaches.running.Done()

	conn, err := websocket.Accept(w, r, AttachProtocol)
	if err != nil {
		att.Abort()

		return
	}

	session, _ := s.cookies.SessionToken(r)
	s.relayAttach(r.Context(), conn, grant, session, id, att)
}

// takeAttach holds a place for one more attach of g's person, by GitHub's numeric id,
// which a rename does not change, and answers what gives it back; false when the
// person's places are taken.
func (s *Server) takeAttach(g *webauth.Grant) (func(), bool) {
	owner := g.Principal.Issuer + "/" + g.Principal.Subject
	if id, ok := g.Principal.GitHubID(); ok {
		owner = "github/" + strconv.FormatInt(id, 10)
	}

	s.attaches.mu.Lock()
	defer s.attaches.mu.Unlock()

	if s.attaches.byOwner[owner] >= attachPerOwner {
		return nil, false
	}

	s.attaches.byOwner[owner]++

	return func() {
		s.attaches.mu.Lock()
		defer s.attaches.mu.Unlock()

		s.attaches.byOwner[owner]--

		if s.attaches.byOwner[owner] <= 0 {
			delete(s.attaches.byOwner, owner)
		}
	}, true
}

// attachEnd is why a stream ended, as the side that saw it says.
type attachEnd struct {
	mu     sync.Mutex
	exited bool
	// exitBy is the one bound an Exit's delivery and the close after it share, and
	// closeBy the close's bound once the closer set it: an Exit that arrives after it
	// takes the earlier of the two.
	exitBy     time.Time
	closeBy    time.Time
	notFrame   bool
	authEnded  bool
	moved      bool
	clientGone bool
}

func (e *attachEnd) set(f func(*attachEnd)) {
	e.mu.Lock()
	defer e.mu.Unlock()

	f(e)
}

// attachRecheckWait bounds one recheck of an open terminal: one that does not answer in
// time ends it, as could-not-tell ends a preview's stream.
const attachRecheckWait = 30 * time.Second

// relayAttach carries frames between the client and the guest until either ends, the
// grant ends, the binding ends or the edge stops, and closes the stream with the code
// that says which (ADR-040), each cause asked in the order the ADR gives. session is the
// session token the request was authenticated by, empty for a bearer token.
func (s *Server) relayAttach(req context.Context, conn *websocket.Conn, g *webauth.Grant, session webauth.Secret,
	id string, att *Attachment,
) {
	// THE AUTHORITY'S LIFE, the grant's and the binding's, which the rechecks run in and
	// which the relay's own end does not end: a refusal that lands while the guest's last
	// frames drain is still heard. The relay's life is a child of it.
	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopBinding := context.AfterFunc(att.Life, endAuthority) //nolint:contextcheck // the binding is a second lifetime the stream ends with
	defer stopBinding()

	ctx, cancel := context.WithCancel(authority)
	defer cancel()

	// refused is closed once a recheck refuses, which the drain and the guest's reader
	// both hear.
	refused := make(chan struct{})

	var end attachEnd

	var wg sync.WaitGroup

	// THE CONNECTION'S OWN READS AND WRITES OUTLIVE ctx: the library closes a connection
	// outright when a read's or a write's context ends, which would leave the client no
	// close code. They end with the bounded close below instead.
	wire := context.WithoutCancel(req)

	// THE GUEST'S FRAMES, one a message; an Exit is sent on and ends the stream. It is
	// recorded before it is written, so no cause racing its delivery closes over it, and the
	// close waits for its write (guestDone).
	guestDone := make(chan struct{})

	wg.Go(func() {
		defer close(guestDone)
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

			// NOTHING MORE IS FORWARDED once the authority, the binding or the edge has
			// ended, an Exit included: a frame the guest sent after them reaches nobody.
			if s.forwardingEnded(authority, g, att, &end) {
				return
			}

			// AN EXIT ENDS THE STREAM AT ONCE, and its delivery and the close after it share
			// one bound from now: a client that stopped reading holds nothing past it.
			if f.Kind == relay.KindExit {
				by := time.Now().Add(s.closeWait())

				end.set(func(e *attachEnd) {
					if !e.closeBy.IsZero() && e.closeBy.Before(by) {
						by = e.closeBy
					}

					e.exited, e.exitBy = true, by
				})
				cancel()

				last, stop := context.WithDeadline(wire, by)
				_ = conn.WriteMessage(last, msg.Bytes()) //nolint:errcheck // the close that follows says how it ended

				stop()

				return
			}

			if err := conn.WriteMessage(wire, msg.Bytes()); err != nil {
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

			// NOTHING MORE OF THE CLIENT'S REACHES THE GUEST once the authority, the
			// binding or the edge has ended or a recheck refused; the connection itself
			// stays for the close that says why.
			if s.forwardingEnded(authority, g, att, &end) {
				return
			}

			if _, err := att.Stream.Write(msg); err != nil {
				return
			}
		}
	})

	// THE OWNER, AND THE SESSION, ASKED AGAIN while the terminal is open, as a request
	// would be: GitHub's word on writing to the workspace, and on the person's sign-in.
	wg.Go(func() {
		// A TERMINAL ON A SHARE is asked again at least every five minutes, whatever the
		// deployment's recheck, since it reaches the owner's sign-in and home for another.
		tick := time.NewTicker(attachRecheckEvery(s.opts.Recheck, att.Shared))
		defer tick.Stop()

		for {
			select {
			case <-authority.Done():
				return
			case <-tick.C:
			}

			moved, ended := s.recheckAttach(authority, g, session, id)

			// A RESULT THE AUTHORITY'S OWN END OUTRAN decides nothing: that end is asked
			// first. One that lands after the relay ended is still heard, since the guest's
			// last frames may still be draining to the client.
			if authority.Err() != nil {
				return
			}

			if moved || ended {
				end.set(func(e *attachEnd) { e.moved, e.authEnded = moved, ended })
				close(refused)
				cancel()

				return
			}
		}
	})

	<-ctx.Done()

	// THE PROXY'S TOKEN THE REQUEST CAME THROUGH, whose expiry ends the request's context
	// and the terminal with it: an authorisation's end, as a token's is.
	if errors.Is(context.Cause(req), errProxyTokenOver) {
		end.set(func(e *attachEnd) { e.authEnded = true })
	}

	code, reason := s.attachClose(g, att, &end)
	closeBy := time.Now().Add(s.closeWait())

	end.set(func(e *attachEnd) { e.closeBy = closeBy })

	// A RELAY THAT ENDED MAY STILL HOLD THE GUEST'S LAST FRAMES, its Exit among them, which
	// the guest's reader reads before the relay's end: it is let finish, within the
	// close's bound, and the cause asked again, so a shell that exited is never reported
	// as a relay lost (and joined again) because the client's input saw the end first.
	// The authorisation's end, the binding's or the edge's stopping cuts it short: nothing
	// more is forwarded to a person who may no longer see it.
	if code == websocket.CloseRelayLost {
		if s.attaches.onDrain != nil {
			s.attaches.onDrain(guestDone)
		}

		// HALF THE CLOSE'S BOUND, so the close itself still has the other half to be
		// answered in and the client reads its code.
		wait := time.NewTimer(time.Until(closeBy) / 2)

		select {
		case <-guestDone:
		case <-wait.C:
		case <-authority.Done():
		case <-refused:
		}

		wait.Stop()

		if errors.Is(context.Cause(req), errProxyTokenOver) {
			end.set(func(e *attachEnd) { e.authEnded = true })
		}

		code, reason = s.attachClose(g, att, &end)
	}

	// AN EXIT IS DELIVERED BEFORE THE CLOSE THAT FOLLOWS IT, both within the earlier of
	// its own bound and the close's.
	if code == websocket.CloseNormal {
		end.mu.Lock()
		if end.exitBy.Before(closeBy) {
			closeBy = end.exitBy
		}
		end.mu.Unlock()

		wait := time.NewTimer(time.Until(closeBy))

		select {
		case <-guestDone:
		case <-wait.C:
		}

		wait.Stop()
	}

	// THE GUEST'S STREAM FIRST, so its reader ends: closed after the shell's exit or the
	// client leaving, which have nothing left to deliver, and aborted for every other
	// cause, so input queued at the node never reaches a guest whose terminal ended for
	// its authority or its compute. Then the client's, within its bound.
	if code == websocket.CloseNormal || code == 0 {
		_ = att.Stream.Close()
	} else {
		att.Abort()
	}

	if code == 0 {
		conn.CloseBy(websocket.CloseNormal, "", closeBy)
	} else {
		conn.CloseBy(code, reason, closeBy)
	}

	// THE RECHECKS END WITH THE STREAM.
	endAuthority()
	wg.Wait()
}

// closeWait is the bound a close's handshake, and an Exit's delivery before it, take.
func (s *Server) closeWait() time.Duration {
	if s.attaches.closeWait != 0 {
		return s.attaches.closeWait
	}

	return websocket.CloseWait()
}

// authorisationEnded says the request's authorisation ended: its grant, or the proxy's
// token it came through, which ends the request's context with errProxyTokenOver while the
// session's grant goes on.
func authorisationEnded(r *http.Request, g *webauth.Grant) bool {
	return !g.Holds() || errors.Is(context.Cause(r.Context()), errProxyTokenOver)
}

// forwardingEnded says nothing more of the guest's may reach the client: the grant, the
// binding or the edge ended, a recheck refused, or the authority's life ended (which
// also carries the proxy's token the request came through). The grant, the binding and
// the edge are asked themselves: the authority hears of their ends on a goroutine of its
// own, a moment later.
func (s *Server) forwardingEnded(authority context.Context, g *webauth.Grant, att *Attachment, end *attachEnd) bool {
	end.mu.Lock()
	refused := end.authEnded || end.moved
	end.mu.Unlock()

	return refused || !g.Holds() || att.Life.Err() != nil || s.base.Err() != nil || authority.Err() != nil
}

// askWithin is ask's answer within recheckWait, whether or not ask honours its context:
// an answer at or past the bound is none, and none is could-not-tell (503).
func (s *Server) askWithin(ctx context.Context, ask func(context.Context) *api.Refusal) *api.Refusal {
	within, cancel := context.WithTimeout(ctx, s.attaches.recheckWait)
	defer cancel()

	got := make(chan *api.Refusal, 1)

	go func() { got <- ask(within) }()

	unknown := &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace could not be read; try again"}

	select {
	case refused := <-got:
		if deadline, _ := within.Deadline(); within.Err() != nil || !time.Now().Before(deadline) {
			return unknown
		}

		return refused
	case <-within.Done():
		return unknown
	}
}

// recheckAttach asks again whether an open terminal stands, within attachRecheckWait,
// answering two causes: a workspace that no longer runs (moved), and everything else
// that refuses, could-not-tell included (ended).
func (s *Server) recheckAttach(ctx context.Context, g *webauth.Grant, session webauth.Secret, id string,
) (bool, bool) {
	check, cancel := context.WithTimeout(ctx, s.attaches.recheckWait)
	defer cancel()

	type answer struct{ moved, ended bool }

	got := make(chan answer, 1)

	go func() {
		// THE SESSION FIRST, whose recheck asks GitHub whether the person's sign-in still
		// stands; a bearer token's revocation reaches the grant itself.
		if session != "" {
			if _, _, refused := s.sessionByHash(check, session.Hash()); refused != nil {
				got <- answer{ended: true}

				return
			}
		}

		refused := s.opts.Attach.Recheck(check, g, id)

		switch {
		case refused == nil:
			got <- answer{}
		case refused.Status == http.StatusConflict:
			got <- answer{moved: true}
		default:
			got <- answer{ended: true}
		}
	}()

	select {
	case a := <-got:
		// AN ANSWER AT THE BOUND IS NOT ONE WITHIN IT, whatever it says: both may be ready
		// at once, and the bound's own cancellation may not have run yet.
		if deadline, _ := check.Deadline(); check.Err() != nil || !time.Now().Before(deadline) {
			return false, true
		}

		return a.moved, a.ended
	case <-check.Done():
		return false, true
	}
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
	case end.authEnded || !g.Holds() || errors.Is(context.Cause(att.Life), ErrAccessRevoked):
		// A SHARE THAT NO LONGER GIVES A TERMINAL is the authorisation ending (#1322), never
		// the workspace moving.
		return websocket.CloseAuthorisationEnded, reasonAuthEnded
	case end.moved || att.Life.Err() != nil:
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

	switch f.Kind {
	case relay.KindData:
		return true
	case relay.KindResize:
		// A WINDOW'S SIZE IS ITS FOUR BYTES, or it is no frame the guest reads.
		_, _, err := relay.ParseResize(f.Payload)

		return err == nil
	default:
		return false
	}
}
